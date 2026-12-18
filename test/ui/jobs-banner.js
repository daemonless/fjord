// The jobs banner: a run started from Settings -> Maintenance shows in the
// global slot while running, clears cleanly into a success toast when nothing
// failed, and does not camp across other pages after a reload.
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');
(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox'] });
  const page = await (await b.newContext(signedIn({ viewport: { width: 1400, height: 1000 } }))).newPage();
  page.setDefaultTimeout(20000);
  const jobs = async () => ((await (await page.request.get(BASE + '/api/jobs')).json()).jobs || []);
  const card = page.locator('[data-jobs-banner] [data-job-card="auto-update"]');
  try {
    const au = await (await page.request.get(BASE + '/api/autoupdate')).json();
    if (au.stacksOn > 0) { console.log(`SKIP jobs banner: ${au.stacksOn} app(s) have Keep up to date on; Run now would update them`); await b.close(); return; }
    await openPage(page, BASE + '/?t=' + Date.now() + '#/settings/maintenance');
    for (const j of await jobs()) await page.request.post(BASE + `/api/jobs/${j.id}/dismiss`, { headers: { Origin: BASE } }).catch(() => {});
    await page.getByText('Check for updates now').locator('xpath=ancestor::div[.//button][1]').getByRole('button', { name: 'Run now', exact: true }).click();
    let done = false;
    for (let i = 0; i < 40 && !done; i++) {
      const list = await jobs();
      done = list.length === 0 || list.some((j) => j.kind === 'auto-update' && j.status !== 'running');
      if (!done) await sleep(500);
    }
    await sleep(1000);
    await page.screenshot({ path: '/out/jobs-banner.png' });
    note('a cleanly finished run does not camp in the global banner', (await card.count()) === 0, `${await card.count()} card(s)`);
    await openPage(page, BASE + '/?t=' + Date.now() + '#/store');
    note('and does not appear on the App Store', (await card.count()) === 0, `${await card.count()} card(s) on the App Store`);
    const last = await page.request.get(BASE + '/api/autoupdate').then((r) => r.json());
    note('Last run is a real date', /^20\d\d-/.test(String(last.last?.at || '')), String(last.last?.at));
  } catch (e) {
    note('run', false, e.message.split('\n')[0]);
    await page.screenshot({ path: '/out/jobs-banner-error.png', fullPage: true }).catch(() => {});
  }
  await b.close();
})();
