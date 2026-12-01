// Timezone settings, searchable combobox, time-format preview, install plan
// pre-fill, and host timezone check on System.
const { chromium } = require('playwright-core');
const { BASE, sleep, signedIn, openPage } = require('./session');

const H = { Origin: BASE, 'Content-Type': 'application/json' };
const pass = (m) => console.log('PASS ' + m);
const fail = (m) => { console.log('FAIL ' + m); process.exitCode = 1; };

(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox'] });
  const ctx = await b.newContext(signedIn({ viewport: { width: 1280, height: 900 } }));
  const page = await ctx.newPage();

  try {
    // 1. Settings: searchable combobox filters and persists America/New_York
    await openPage(page, BASE + '/#/settings');
    await page.waitForSelector('#fjord-timezone', { timeout: 10000 });
    await page.locator('[data-time-format] button', { hasText: 'ISO 8601' }).click();

    const tzInput = page.locator('#fjord-timezone');
    await tzInput.click();
    await tzInput.fill('new york');
    await page.waitForSelector('[role="listbox"] [role="option"]', { timeout: 5000 });
    await page.screenshot({ path: '/out/1-settings-combobox.png' });

    await page.locator('[role="listbox"] [role="option"]', { hasText: 'America/New_York' }).dispatchEvent('mousedown');
    await sleep(500);
    const isoNote = await page.locator('[data-time-format-note]').innerText();
    if (isoNote.includes('-05:00') || isoNote.includes('-04:00')) {
      pass('Settings preview updated to America/New_York offset: ' + isoNote);
    } else {
      fail('Settings preview did not reflect America/New_York: ' + isoNote);
    }

    // Reload to verify persistence from daemon settings.json
    await openPage(page, BASE + '/#/settings');
    await page.waitForSelector('#fjord-timezone', { timeout: 10000 });
    await sleep(300);
    const persisted = await page.locator('#fjord-timezone').inputValue();
    if (persisted === 'America/New_York') {
      pass('Timezone override persisted across reload: ' + persisted);
    } else {
      fail('Expected America/New_York after reload, got: ' + persisted);
    }

    // 2. Install wizard: TZ pre-filled from configured timezone and uses combobox
    await openPage(page, BASE + '/#/store');
    await page.getByPlaceholder(/Search apps/).fill('radarr');
    await sleep(500);
    await page.getByRole('button', { name: /^Install/ }).first().click();
    await page.getByRole('button', { name: 'Install', exact: true }).waitFor({ timeout: 10000 });
    await page.getByLabel('Name', { exact: true }).waitFor({ timeout: 10000 });
    if (!(await page.locator('#TZ').isVisible().catch(() => false))) {
      const optBtn = page.getByRole('button', { name: /^Options/ }).first();
      await optBtn.waitFor({ timeout: 10000 });
      await optBtn.click();
      const adv = page.locator('summary', { hasText: 'Advanced' }).first();
      await adv.waitFor({ timeout: 10000 });
      await adv.click();
    }
    await page.waitForSelector('#TZ', { timeout: 10000 });
    const wizTZ = await page.locator('#TZ').inputValue();
    const role = await page.locator('#TZ').getAttribute('role');
    await page.locator('#TZ').scrollIntoViewIfNeeded();
    await page.screenshot({ path: '/out/2-wizard-tz.png' });
    if (wizTZ === 'America/New_York' && role === 'combobox') {
      pass('Install wizard pre-filled TZ combobox with America/New_York');
    } else {
      fail(`Wizard TZ mismatch: value=${wizTZ} role=${role}`);
    }

    // 3. System page: host timezone check shown for Podman/all engines
    await openPage(page, BASE + '/#/system');
    const passingBtn = page.locator('[data-checks-passing]').first();
    if (await passingBtn.isVisible({ timeout: 5000 }).catch(() => false)) {
      await passingBtn.click();
    }
    const hostTz = page.locator('text=host timezone').first();
    if (await hostTz.isVisible({ timeout: 10000 }).catch(() => false)) {
      await hostTz.scrollIntoViewIfNeeded();
      await page.screenshot({ path: '/out/3-system-tz.png' });
      pass('System page shows host timezone check');
    } else {
      fail('System page missing host timezone check');
    }
  } finally {
    // Always restore Automatic timezone on the host
    await page.request.put(BASE + '/api/settings/timezone', { headers: H, data: { timezone: '' } }).catch(() => {});
    await b.close();
  }
})();
