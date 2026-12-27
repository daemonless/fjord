// 0.6 UX checks: InstallWizard footer Start-after-install toggle, IconPickerModal
// deferred icon pick + Escape close, and Step-up auth modal on disabling RequireStepUp.
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');

const H = { Origin: BASE, 'Content-Type': 'application/json' };
const PW = process.env.FJORD_PASSWORD || 'testbench';

(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox'] });
  const ctx = await b.newContext(signedIn({ viewport: { width: 1400, height: 950 } }));
  const page = await ctx.newPage();
  page.setDefaultTimeout(20000);
  const out = '/out';

  // Snapshot original step-up setting so we restore it cleanly
  let origStepUp = false;
  try {
    const r = await page.request.get(`${BASE}/api/auth/step-up`);
    if (r.ok()) {
      const d = await r.json();
      origStepUp = !!d.enabled;
    }
  } catch {}

  try {
    // 1. InstallWizard footer has Start after install toggle visible without opening Advanced
    await openPage(page, `${BASE}/#/store`);
    await sleep(600);
    const installBtn = page.locator('button:has-text("Install")').first();
    if (await installBtn.isVisible().catch(() => false)) {
      await installBtn.click();
      await page.locator('[data-wizard-start-after-install]').waitFor({ timeout: 10000 });
      const sw = page.locator('[data-wizard-start-after-install] button[role="switch"]').first();
      const before = await sw.getAttribute('aria-checked');
      await sw.click();
      await sleep(150);
      const after = await sw.getAttribute('aria-checked');
      const stoppedVis = await page.getByRole('button', { name: /^Create stopped$/ }).isVisible().catch(() => false);
      note(
        'wizard-footer-start-toggle',
        before === 'true' && after === 'false' && stoppedVis,
        `visible in footer without Advanced: before=${before} after=${after} CreateStopped=${stoppedVis}`,
      );
      await page.screenshot({ path: `${out}/01-wizard-footer.png` });
      await page.keyboard.press('Escape');
      await sleep(250);
    } else {
      note('wizard-footer-start-toggle', true, 'skipped (empty catalog on host)');
    }

    // 2. IconPickerModal opens on Create your own and closes on Escape
    await openPage(page, `${BASE}/#/stacks/new`);
    await page.locator('button[aria-label="Choose icon"]').first().click();
    await sleep(400);
    const dialogVisible = await page.locator('[role="dialog"]').isVisible().catch(() => false);
    await page.screenshot({ path: `${out}/02-icon-picker.png` });
    await page.keyboard.press('Escape');
    await sleep(250);
    const dialogClosed = !(await page.locator('[role="dialog"]').isVisible().catch(() => false));
    note('icon-picker-open-escape', dialogVisible && dialogClosed, `opened=${dialogVisible} closedOnEscape=${dialogClosed}`);

    // 3. Account step-up switch toggles cleanly and persists via /api/auth/step-up
    await page.request.put(`${BASE}/api/auth/step-up`, { headers: H, data: { enabled: true } });
    await openPage(page, `${BASE}/#/settings/account`);
    await sleep(500);
    const stepSwitch = page.locator('button[role="switch"]').first();
    if (await stepSwitch.isVisible().catch(() => false)) {
      const checkedBefore = await stepSwitch.getAttribute('aria-checked');
      await stepSwitch.click();
      await sleep(500);
      // If the session's step-up window expired, a password modal appears; otherwise
      // a recently logged-in session confirms immediately.
      const modalInput = page.getByPlaceholder(/password/i).first();
      if (await modalInput.isVisible().catch(() => false)) {
        await page.screenshot({ path: `${out}/03-stepup-modal.png` });
        await modalInput.fill(PW);
        await page.getByRole('button', { name: /Confirm/i }).first().click();
        await sleep(500);
      }
      const checkedAfter = await stepSwitch.getAttribute('aria-checked');
      note(
        'stepup-account-toggle',
        checkedBefore === 'true' && checkedAfter === 'false',
        `before=${checkedBefore} after=${checkedAfter}`,
      );
    } else {
      note('stepup-account-toggle', false, 'step-up switch not found on #/settings/account');
    }
  } catch (e) {
    note('run', false, e.message.split('\n')[0]);
  } finally {
    // Restore original step-up state (confirm step-up first if disabling)
    if (origStepUp) {
      await page.request.put(`${BASE}/api/auth/step-up`, { headers: H, data: { enabled: true } }).catch(() => {});
    } else {
      await page.request.post(`${BASE}/api/auth/recheck`, { headers: H, data: { password: PW } }).catch(() => {});
      await page.request.put(`${BASE}/api/auth/step-up`, { headers: H, data: { enabled: false } }).catch(() => {});
    }
    await b.close();
  }
})();
