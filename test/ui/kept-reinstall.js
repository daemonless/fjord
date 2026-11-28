// Real ZFS kept-data reinstall & "Start fresh instead" set-aside test (#347).
// Driven in 3 steps by kept-reinstall.sh so host sentinel files can be written
// and verified on both the fresh and set-aside datasets.
// needs: freebsd
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');
const STEP = process.env.STEP || 'install-first';

async function getDetail(page, name) {
  const r = await page.request.get(`${BASE}/api/stacks/${name}`);
  return r.ok() ? r.json() : null;
}

async function waitRunning(page, name) {
  for (let i = 0; i < 60; i++) {
    const d = await getDetail(page, name);
    if (d?.name && !d.busy && d.status?.state === 'running') return d;
    await sleep(2500);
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
    if (STEP === 'install-first') {
      await openPage(page, BASE + '/');
      await page.getByText('App Store', { exact: true }).first().click();
      await page.getByPlaceholder(/Search apps/).fill('syncthing');
      await page.getByRole('button', { name: /^Install/ }).first().click();
      const install = page.getByRole('button', { name: 'Install', exact: true });
      await install.waitFor();
      await page.getByLabel('Name', { exact: true }).fill('t-kr');
      if (!(await page.locator('#WEB_PORT').isVisible().catch(() => false))) {
        await page.getByRole('button', { name: /^Options/ }).first().click();
      }
      if (await page.locator('#WEB_PORT').isVisible().catch(() => false)) {
        await page.locator('#WEB_PORT').fill('3149');
      }
      await install.click();
      const d = await waitRunning(page, 't-kr');
      note('first install running on own dataset', d?.status?.state === 'running' && d?.state?.dataset === 'zroot/t-krapps/t-kr', `state=${d?.status?.state} dataset=${d?.state?.dataset}`);
    } else if (STEP === 'delete-and-fresh') {
      // Delete t-kr keeping data.
      await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-kr');
      await sleep(1200);
      await page.getByTitle('More Actions').click();
      await page.getByRole('button', { name: /Delete…/ }).click();
      const delDialog = page.getByRole('alertdialog');
      await delDialog.waitFor();
      await delDialog.getByText(/Its app data/).waitFor();
      await delDialog.getByRole('button', { name: 'Delete', exact: true }).click();
      let gone = false;
      for (let i = 0; i < 30; i++) {
        if ((await page.request.get(`${BASE}/api/stacks/t-kr`)).status() === 404) { gone = true; break; }
        await sleep(1500);
      }
      note('deleted t-kr keeping its ZFS dataset', gone, gone ? '404' : 'still exists');

      // System -> Cleanup shows kept dataset with "Install again".
      await openPage(page, BASE + '/?t=' + Date.now() + '#/system/cleanup');
      await sleep(1500);
      const keptRow = page.locator('[data-leftover="/t-krapps/t-kr"]');
      await keptRow.waitFor({ timeout: 20000 });
      const installAgain = keptRow.getByRole('button', { name: 'Install again', exact: true });
      note('Cleanup offers Install again on kept dataset', await installAgain.isVisible(), 'visible');
      await installAgain.click();

      // Wizard opens with kept-data notice -> flip "Start fresh instead" -> verify set-aside wording.
      const banner = page.locator('[data-wizard-kept-data]');
      await banner.waitFor({ timeout: 20000 });
      const beforeText = (await banner.innerText()).replace(/\s+/g, ' ');
      note('wizard recognizes kept data (reuse by default)', beforeText.includes('It will be used.'), JSON.stringify(beforeText));
      await banner.getByRole('switch', { name: 'Start fresh instead' }).click();
      await sleep(400);
      const afterText = (await banner.innerText()).replace(/\s+/g, ' ');
      note('Start fresh instead switches notice to set-aside', afterText.includes('It will be set aside.'), JSON.stringify(afterText));

      if (!(await page.locator('#WEB_PORT').isVisible().catch(() => false))) {
        await page.getByRole('button', { name: /^Options/ }).first().click();
      }
      if (await page.locator('#WEB_PORT').isVisible().catch(() => false)) {
        await page.locator('#WEB_PORT').fill('3149');
      }
      await page.getByRole('button', { name: 'Install', exact: true }).click();
      const d = await waitRunning(page, 't-kr');
      note('fresh reinstall running on clean dataset', d?.status?.state === 'running' && d?.state?.dataset === 'zroot/t-krapps/t-kr', `state=${d?.status?.state} dataset=${d?.state?.dataset}`);
    } else if (STEP === 'cleanup') {
      // On ZFS, a set-aside dataset becomes a kept copy of the stack in History -> Restore points.
      await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-kr/history');
      await sleep(1200);
      const rp = await (await page.request.get(`${BASE}/api/stacks/t-kr/restore-points`)).json();
      const setAside = (rp.keptCopies || []).find((c) => (c.dataset || '').includes('t-kr.kept-'));
      note('set-aside ZFS dataset recorded as a kept copy of t-kr', !!setAside, setAside ? setAside.dataset : JSON.stringify(rp.keptCopies));
      await page.getByRole('button', { name: /^Restore points/ }).click();
      await sleep(600);
      const listText = (await page.locator('[data-restore-points]').innerText()).replace(/\s+/g, ' ');
      note('Restore points tab shows the set-aside kept copy', listText.includes('Kept until'), JSON.stringify(listText));

      // Delete the fresh t-kr stack WITH its data -> destroys both live dataset and its kept copy.
      await openPage(page, BASE + '/?t=' + Date.now() + '#/stacks/t-kr');
      await sleep(1200);
      await page.getByTitle('More Actions').click();
      await page.getByRole('button', { name: /Delete…/ }).click();
      const delDialog = page.getByRole('alertdialog');
      await delDialog.waitFor();
      await delDialog.getByLabel(/Also delete its app data/).check();
      await delDialog.getByRole('button', { name: 'Delete stack and data', exact: true }).click();
      let gone = false;
      for (let i = 0; i < 30; i++) {
        if ((await page.request.get(`${BASE}/api/stacks/t-kr`)).status() === 404) { gone = true; break; }
        await sleep(1500);
      }
      note('fresh t-kr deleted with data and kept copy', gone, gone ? '404' : 'still exists');
    }

    note(`no pageerror (${STEP})`, errors.length === 0, errors.join(' | ') || 'none');
    await page.screenshot({ path: `/out/kept-reinstall-${STEP}.png`, fullPage: true });
  } catch (e) {
    note(`run (${STEP})`, false, e.message.split('\n')[0]);
    await page.screenshot({ path: `/out/kept-reinstall-${STEP}-error.png`, fullPage: true }).catch(() => {});
  } finally {
    await b.close();
  }
})();
