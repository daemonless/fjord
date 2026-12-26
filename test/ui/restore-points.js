// Full ZFS restore points, daily scheduler, Keep forever, and kept-data
// lifecycle through the real UI. Driven in 4 steps by restore-points.sh so
// host sentinel files can be written and checked between browser actions.
// needs: freebsd
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');
const H = { Origin: BASE, 'Content-Type': 'application/json' };
const STEP = process.env.STEP || 'setup';

async function getDetail(page, name) {
  const r = await page.request.get(`${BASE}/api/stacks/${name}`);
  return r.ok() ? r.json() : null;
}

async function getRP(page, name) {
  return (await page.request.get(`${BASE}/api/stacks/${name}/restore-points`)).json();
}

async function waitScheduleDone(page, prevAt) {
  for (let i = 0; i < 60; i++) {
    const s = await (await page.request.get(`${BASE}/api/settings/restore-points`)).json();
    if (!s.running && s.last?.at && s.last.at !== prevAt) return s.last;
    await sleep(1000);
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
    if (STEP === 'setup') {
      await openPage(page, BASE + '/');
      await page.getByText('App Store', { exact: true }).first().click();
      await page.getByPlaceholder(/Search apps/).fill('syncthing');
      await page.getByRole('button', { name: /^Install/ }).first().click();
      const install = page.getByRole('button', { name: 'Install', exact: true });
      await install.waitFor();
      await page.getByLabel('Name', { exact: true }).fill('t-rp');
      if (!(await page.locator('#WEB_PORT').isVisible().catch(() => false))) {
        await page.getByRole('button', { name: /^Options/ }).first().click();
      }
      if (await page.locator('#WEB_PORT').isVisible().catch(() => false)) {
        await page.locator('#WEB_PORT').fill('3148');
      }
      await install.click();
      let d;
      for (let i = 0; i < 60; i++) {
        d = await getDetail(page, 't-rp');
        if (d?.name && !d.busy && d.status?.state === 'running') break;
        await sleep(2500);
      }
      note('t-rp installed on own dataset', d?.status?.state === 'running' && d?.state?.dataset === 'zroot/t-rpapps/t-rp', `state=${d?.status?.state} dataset=${d?.state?.dataset}`);
    } else if (STEP === 'save-manual') {
      await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-rp/history');
      await sleep(1200);
      await page.getByRole('button', { name: '+ Save restore point' }).click();
      const modal = page.getByRole('dialog');
      await modal.waitFor();
      await modal.locator('input').first().fill('before-change');
      await modal.getByRole('button', { name: 'Save restore point', exact: true }).click();
      await sleep(2000);
      const rp = await getRP(page, 't-rp');
      const snap = (rp.snapshots || []).find((s) => s.note === 'before-change');
      note('manual restore point with note saved', !!snap, snap ? snap.name : 'not found');
    } else if (STEP === 'restore-and-keep') {
      await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-rp/history');
      await sleep(1200);
      await page.getByRole('button', { name: /^Restore points/ }).click();
      await sleep(600);
      const row = page.locator('[data-restore-points] li', { hasText: 'before-change' }).first();
      await row.getByRole('button', { name: 'Restore', exact: true }).click();
      const modal = page.getByRole('dialog');
      await modal.waitFor();
      await modal.getByRole('button', { name: 'Restore and save current data', exact: true }).click();
      // Wait for modal close and stack running again.
      await modal.waitFor({ state: 'hidden', timeout: 60000 });
      await sleep(2000);
      const d = await getDetail(page, 't-rp');
      const rp = await getRP(page, 't-rp');
      note('restore completed and app restarted', d?.status?.state === 'running', `state=${d?.status?.state}`);
      note('saved copy created before restore', (rp.keptCopies || []).length >= 1, `keptCopies=${(rp.keptCopies || []).length}`);

      // Toggle Keep forever ON and OFF on the kept copy via More options menu.
      await page.getByRole('button', { name: /^Restore points/ }).click();
      await sleep(600);
      const copyRow = page.locator('[data-restore-points] li', { hasText: 'Before restore' }).first();
      await copyRow.getByRole('button', { name: 'More options' }).click();
      await copyRow.getByRole('button', { name: 'Keep forever', exact: true }).click();
      await sleep(1200);
      const rp2 = await getRP(page, 't-rp');
      const c2 = (rp2.keptCopies || [])[0];
      note('kept copy toggled to Keep forever', !!c2 && !c2.until, JSON.stringify(c2));

      await copyRow.getByRole('button', { name: 'More options' }).click();
      await copyRow.getByRole('button', { name: /^Expire on / }).click();
      await sleep(1200);
      const rp3 = await getRP(page, 't-rp');
      const c3 = (rp3.keptCopies || [])[0];
      note('kept copy toggled back to timed expiry', !!c3 && !!c3.until, JSON.stringify(c3));

      // Delete the kept copy via UI.
      await copyRow.getByRole('button', { name: 'More options' }).click();
      await copyRow.getByRole('button', { name: /^Delete \(/ }).click();
      const delModal = page.getByRole('dialog');
      await delModal.waitFor();
      await delModal.getByRole('button', { name: /^Delete / }).click();
      await delModal.waitFor({ state: 'hidden', timeout: 30000 });
      await sleep(1000);
      const rp4 = await getRP(page, 't-rp');
      note('kept copy deleted via UI', (rp4.keptCopies || []).length === 0, `keptCopies=${(rp4.keptCopies || []).length}`);
    } else if (STEP === 'daily-and-kept') {
      // 1. Set per-stack policy to Daily in Stack -> Settings.
      await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-rp/settings');
      await sleep(1200);
      const pol = page.locator('[data-restore-point-policy]');
      await pol.getByRole('button', { name: 'Daily', exact: true }).click();
      await sleep(1000);
      const rpAfterPol = await getRP(page, 't-rp');
      note('per-stack policy set to Daily', rpAfterPol.policy === 'daily', `policy=${rpAfterPol.policy}`);

      // Stop syncthing before checking unchanged-skip so background writes
      // between runs do not legitimately trigger a new snapshot.
      await page.request.post(`${BASE}/api/stacks/t-rp/down`, { headers: { Origin: BASE } }).catch(() => {});
      for (let i = 0; i < 30; i++) {
        const d = await getDetail(page, 't-rp');
        if (!d?.busy && d?.status?.state !== 'running') break;
        await sleep(1000);
      }

      // 2. Run Daily restore points now from Settings -> Maintenance.
      const beforeRun1 = (await (await page.request.get(`${BASE}/api/settings/restore-points`)).json()).last?.at || '';
      await openPage(page, BASE + '/?t=' + Date.now() + '#/settings/maintenance');
      await sleep(1200);
      const rpRunBtn = page.getByText('Daily restore points').locator('xpath=ancestor::div[.//button][1]').getByRole('button', { name: 'Run now', exact: true });
      await rpRunBtn.click();
      const run1 = await waitScheduleDone(page, beforeRun1);
      note('daily restore points Run now completed', !!run1 && (run1.failed || 0) === 0, run1 ? `${run1.saved} saved, ${run1.skipped} skipped, ${run1.failed} failed` : 'timeout');

      // Run again unchanged -> should skip unchanged (not add another daily snap).
      const snapsBefore = ((await getRP(page, 't-rp')).snapshots || []).length;
      await rpRunBtn.click();
      const run2 = await waitScheduleDone(page, run1?.at || beforeRun1);
      const snapsAfter = ((await getRP(page, 't-rp')).snapshots || []).length;
      note('second daily run skips unchanged without duplicate snapshot', !!run2 && (run2.failed || 0) === 0 && snapsAfter === snapsBefore, `${run2 ? `${run2.saved} saved, ${run2.skipped} skipped` : 'timeout'}; snaps ${snapsBefore}->${snapsAfter}`);

      // 3. Delete t-rp keeping its app data (default unchecked), then clean it up from System -> Cleanup.
      await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-rp');
      await sleep(1200);
      await page.getByTitle('More Actions').click();
      await page.getByRole('button', { name: /Delete…/ }).click();
      const delDialog = page.getByRole('alertdialog');
      await delDialog.waitFor();
      await delDialog.getByText(/Its app data/).waitFor();
      const delDataCheck = delDialog.getByLabel(/Also delete its app data/);
      note('delete dialog leaves app data kept by default', !(await delDataCheck.isChecked()), 'checked=' + (await delDataCheck.isChecked()));
      await delDialog.getByRole('button', { name: 'Delete', exact: true }).click();
      let gone = false;
      for (let i = 0; i < 30; i++) {
        if ((await page.request.get(`${BASE}/api/stacks/t-rp`)).status() === 404) { gone = true; break; }
        await sleep(1500);
      }
      note('t-rp stack deleted while keeping data', gone, gone ? 'stack 404' : 'still exists');

      // Verify kept data appears in System -> Cleanup and delete it cleanly via UI.
      await openPage(page, BASE + '/?t=' + Date.now() + '#/system/cleanup');
      await sleep(1500);
      const keptRow = page.locator('[data-leftover="/t-rpapps/t-rp"]');
      await keptRow.waitFor({ timeout: 20000 });
      note('kept data listed in System -> Cleanup', await keptRow.isVisible(), 'visible');
      await keptRow.getByTitle('Remove this folder').click();
      await keptRow.getByRole('button', { name: 'Delete for good', exact: true }).click();
      await keptRow.waitFor({ state: 'hidden', timeout: 20000 }).catch(() => {});
      await sleep(1500);
      const leftAfter = (await (await page.request.get(`${BASE}/api/maintenance/leftovers`)).json()).folders || [];
      note('kept data removed from System -> Cleanup', !leftAfter.some((f) => f.path === '/t-rpapps/t-rp'), `remaining=${leftAfter.length}`);
    }

    note(`no pageerror (${STEP})`, errors.length === 0, errors.join(' | ') || 'none');
    await page.screenshot({ path: `/out/restore-points-${STEP}.png`, fullPage: true });
  } catch (e) {
    note(`run (${STEP})`, false, e.message.split('\n')[0]);
    await page.screenshot({ path: `/out/restore-points-${STEP}-error.png`, fullPage: true }).catch(() => {});
  } finally {
    await b.close();
  }
})();
