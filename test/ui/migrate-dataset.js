// Real ZFS dataset migration through Settings -> Maintenance -> App datasets:
//   1. Single-app in-place move (t-mig-a) with backup kept + JobsBanner
//   2. Stateless app (t-mig-none) labeled "No app data" and excluded from Move all
//   3. Cross-location bulk Move all (t-mig-b, t-mig-c) with backup unchecked + compose path rewrite
//   4. Manual restore point on the newly migrated dataset (t-mig-a)
// needs: freebsd
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');
const H = { Origin: BASE, 'Content-Type': 'application/json' };
const IMG = 'ghcr.io/daemonless/openspeedtest:latest';

const makeCompose = (port, vol) =>
  `services:\n  web:\n    image: ${IMG}\n    ports:\n      - "${port}:3000"\n` +
  (vol ? `    volumes:\n      - ${vol}:/data\n` : '');

async function saveAndUp(page, name, port, vol) {
  const sr = await page.request.post(`${BASE}/api/stacks/${name}/save`, {
    headers: H,
    data: { compose: makeCompose(port, vol), env: '' },
  });
  if (!sr.ok()) throw new Error(`save ${name}: ${sr.status()} ${await sr.text()}`);
  const ur = await page.request.post(`${BASE}/api/stacks/${name}/up`, { headers: H, timeout: 180000 });
  await ur.text();
  for (let i = 0; i < 40; i++) {
    const d = await (await page.request.get(`${BASE}/api/stacks/${name}`)).json();
    if (!d.busy && d.status?.state === 'running') return d;
    await sleep(1500);
  }
  throw new Error(`${name} did not reach running`);
}

async function waitJobsIdle(page, kind) {
  for (let i = 0; i < 90; i++) {
    const j = (await (await page.request.get(`${BASE}/api/jobs`)).json()).jobs || [];
    const hit = j.find((x) => x.kind === kind);
    if (hit && hit.status !== 'running') return hit;
    await sleep(1500);
  }
  return null;
}

(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox'] });
  const page = await (await b.newContext(signedIn({ viewport: { width: 1400, height: 1100 } }))).newPage();
  page.setDefaultTimeout(30000);
  const errors = [];
  page.on('pageerror', (e) => errors.push(e.message));
  try {
    // Seed 3 plain-folder stacks (one in-place under /t-migapps, two cross-location under /t-migplain) + 1 stateless stack.
    await saveAndUp(page, 't-mig-a', 3141, '/t-migapps/t-mig-a');
    await saveAndUp(page, 't-mig-b', 3142, '/t-migplain/t-mig-b');
    await saveAndUp(page, 't-mig-c', 3143, '/t-migplain/t-mig-c');
    await saveAndUp(page, 't-mig-none', 3144, null);

    // Clear old jobs so JobsBanner assertions see only this test's runs.
    const oldJobs = (await (await page.request.get(`${BASE}/api/jobs`)).json()).jobs || [];
    for (const j of oldJobs) {
      await page.request.post(`${BASE}/api/jobs/${j.id}/dismiss`, { headers: { Origin: BASE } }).catch(() => {});
    }

    await openPage(page, BASE + '/?t=' + Date.now() + '#/settings/maintenance');
    await sleep(1500);

    // Expand App datasets if collapsed.
    const manageBtn = page.getByRole('button', { name: /App datasets|Manage/ }).first();
    if (await page.getByText('Manage', { exact: true }).isVisible().catch(() => false)) {
      await page.getByText('Manage', { exact: true }).click();
      await sleep(500);
    }

    // Stateless app shows "No app data" (not "Plain folder").
    const noneRow = page.locator('li', { hasText: 't-mig-none' }).first();
    const noneText = (await noneRow.innerText()).replace(/\s+/g, ' ');
    note('stateless app shows No app data', noneText.includes('No app data') && !noneText.includes('Plain folder'), JSON.stringify(noneText));

    // Move all button counts only the 3 eligible plain-folder apps, never t-mig-none.
    const moveAllText = (await page.locator('[data-migrate-all]').innerText()).trim();
    note('Move all counts only eligible stateful apps (3)', moveAllText.includes('(3)'), moveAllText);

    // 1. Single-app in-place move (t-mig-a) with backup kept (checked by default).
    const rowA = page.locator('li', { hasText: 't-mig-a' }).first();
    await rowA.getByRole('button', { name: 'Move to dataset…' }).click();
    const modalA = page.getByRole('dialog');
    await modalA.waitFor();
    const keepBoxA = modalA.locator('input[type="checkbox"]');
    note('single-app modal defaults keep-backup checked', await keepBoxA.isChecked(), 'checked=' + (await keepBoxA.isChecked()));
    await modalA.getByRole('button', { name: 'Move to dataset', exact: true }).click();

    const jobA = await waitJobsIdle(page, 'migrate-dataset');
    note('single-app migration job succeeded', jobA?.status === 'done', jobA ? `${jobA.status}: ${jobA.summary}` : 'timeout');
    const detA = await (await page.request.get(`${BASE}/api/stacks/t-mig-a`)).json();
    note('t-mig-a running on own dataset zroot/t-migapps/t-mig-a', detA.status?.state === 'running' && detA.state?.dataset === 'zroot/t-migapps/t-mig-a', `state=${detA.status?.state} dataset=${detA.state?.dataset}`);
    const rowAAfter = page.locator('li', { hasText: 't-mig-a' }).first();
    await rowAAfter.getByText('Own dataset', { exact: true }).waitFor({ timeout: 15000 }).catch(() => {});
    const rowAText = (await rowAAfter.innerText()).replace(/\s+/g, ' ');
    note('t-mig-a row updated to Own dataset', rowAText.includes('Own dataset'), JSON.stringify(rowAText));

    // 2. Bulk cross-location Move all (t-mig-b, t-mig-c) with backup unchecked.
    const moveAllBtn = page.locator('[data-migrate-all]');
    await moveAllBtn.waitFor();
    const moveAll2 = (await moveAllBtn.innerText()).trim();
    note('Move all now lists 2 remaining eligible apps', moveAll2.includes('(2)'), moveAll2);
    await moveAllBtn.click();
    const modalAll = page.getByRole('dialog');
    await modalAll.waitFor();
    await modalAll.locator('input[type="checkbox"]').uncheck();
    await modalAll.getByRole('button', { name: /^Move all \(2\)$/ }).click();

    const jobAll = await waitJobsIdle(page, 'migrate-all');
    note('bulk Move all job succeeded', jobAll?.status === 'done', jobAll ? `${jobAll.status}: ${jobAll.summary}` : 'timeout');
    await sleep(1500);

    const detB = await (await page.request.get(`${BASE}/api/stacks/t-mig-b`)).json();
    const detC = await (await page.request.get(`${BASE}/api/stacks/t-mig-c`)).json();
    note(
      't-mig-b moved cross-location with rewritten compose path',
      detB.status?.state === 'running' && detB.state?.dataset === 'zroot/t-migapps/t-mig-b' && (detB.compose || '').includes('/t-migapps/t-mig-b') && !(detB.compose || '').includes('/t-migplain/t-mig-b'),
      `state=${detB.status?.state} dataset=${detB.state?.dataset}`,
    );
    note(
      't-mig-c moved cross-location with rewritten compose path',
      detC.status?.state === 'running' && detC.state?.dataset === 'zroot/t-migapps/t-mig-c' && (detC.compose || '').includes('/t-migapps/t-mig-c') && !(detC.compose || '').includes('/t-migplain/t-mig-c'),
      `state=${detC.status?.state} dataset=${detC.state?.dataset}`,
    );

    // 3. Migrated app t-mig-a can immediately save a manual restore point.
    await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-mig-a/history');
    await sleep(1200);
    await page.getByRole('button', { name: '+ Save restore point' }).click();
    const saveModal = page.getByRole('dialog');
    await saveModal.waitFor();
    await saveModal.locator('input').first().fill('post-migration');
    await saveModal.getByRole('button', { name: 'Save restore point', exact: true }).click();
    await sleep(2000);
    const rpData = await (await page.request.get(`${BASE}/api/stacks/t-mig-a/restore-points`)).json();
    const hasPostMig = (rpData.snapshots || []).some((s) => s.note === 'post-migration');
    note('manual restore point saved on newly migrated dataset', hasPostMig, `snapshots=${(rpData.snapshots || []).length}`);

    note('no pageerror during migration suite', errors.length === 0, errors.join(' | ') || 'none');
    await page.screenshot({ path: '/out/migrate-dataset.png', fullPage: true });
  } catch (e) {
    note('run', false, e.message.split('\n')[0]);
    await page.screenshot({ path: '/out/migrate-dataset-error.png', fullPage: true }).catch(() => {});
  } finally {
    await b.close();
  }
})();
