// "Don't show again" on a condition banner: it lives inside the More options
// menu, hides the condition for good (in this browser and after a reload),
// System -> Checks suppresses the global banner while listing the check inline
// with "Show its banner again", and taking that offer brings it back on /.
const { chromium } = require('playwright-core');
const { signedIn, openPage } = require('./session');
const BASE = 'http://127.0.0.1:3567';
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const note = (id, ok, msg) => console.log(`${ok ? 'PASS' : 'FAIL'} ${id}: ${msg}`);

async function visibleConditionId(page) {
  await sleep(1200);
  const card = page.locator('[data-condition-card]').first();
  if (!(await card.isVisible().catch(() => false))) return '';
  return (await card.getAttribute('data-condition-card')) || '';
}

(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox'] });
  const page = await (await b.newContext(signedIn({ viewport: { width: 1400, height: 1100 } }))).newPage();
  page.setDefaultTimeout(30000);
  let id = '';
  try {
    await openPage(page, BASE + '/?t=' + Date.now());
    id = await visibleConditionId(page);
    if (!id) {
      console.log('SKIP mute: this host shows no condition banner');
      await b.close();
      return;
    }
    await page.screenshot({ path: '/out/mute-before.png', fullPage: true });
    await page.locator(`[data-condition-card="${id}"]`).getByRole('button', { name: 'More options' }).click();
    await page.locator(`[data-mute="${id}"]`).click();
    await page.getByText(/Turned off/).first().waitFor({ timeout: 10000 }).catch(() => {});
    const afterId = await visibleConditionId(page);
    note(`"Don't show again" takes the ${id} banner away`, afterId !== id, `active banner now: ${afterId || 'none'}`);
    await openPage(page, BASE + '/?t=' + Date.now());
    note('still gone after a reload', (await visibleConditionId(page)) !== id, 'checked');

    await openPage(page, BASE + '/?t=' + Date.now() + '#/system');
    const row = page.locator(`[data-check="${id}"]`);
    await row.waitFor();
    note('System -> Checks suppresses global condition banners', (await page.locator('[data-condition-card]').count()) === 0, 'checked');
    const back = page.locator(`[data-unmute="${id}"]`);
    note('System still lists the check, with its banner on offer', await back.isVisible().catch(() => false), (await row.innerText()).replace(/\s+/g, ' ').slice(0, 140));
    await page.screenshot({ path: '/out/mute-system.png', fullPage: true });
    await back.click();
    await sleep(1500);
    note('the offer goes once taken', !(await back.isVisible().catch(() => false)), 'checked');
    await openPage(page, BASE + '/?t=' + Date.now());
    const restored = await visibleConditionId(page);
    note('and the banner is back on Dashboard', restored === id || (await page.locator('[data-banner-more]').isVisible().catch(() => false)), `active: ${restored || 'none'}`);
    id = '';
  } catch (e) {
    note('run', false, e.message.split('\n')[0]);
    await page.screenshot({ path: '/out/mute-error.png', fullPage: true }).catch(() => {});
  }
  if (id) await page.request.post(BASE + '/api/conditions/mute', { data: { id, muted: false }, headers: { Origin: BASE } }).catch(() => {});
  await b.close();
})();
