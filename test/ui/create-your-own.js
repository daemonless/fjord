// Unified "Create your own" flow: choice cards (Jail/Container + Compose stack),
// friendly word-word default names, monogram vowel-skipping, deferred icon picker,
// and Start after creating toggle (default ON, stopped create on both Compose and Jail).
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');

const H = { Origin: BASE, 'Content-Type': 'application/json' };
const LINUX = process.env.HOST_OS === 'linux';
const STACK_COMPOSE = 't-cyo-compose';
const STACK_JAIL = 't-cyo-jail';

(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox'] });
  const ctx = await b.newContext(signedIn({ viewport: { width: 1400, height: 950 } }));
  const page = await ctx.newPage();
  page.setDefaultTimeout(20000);
  const out = '/out';

  for (const s of [STACK_COMPOSE, STACK_JAIL]) {
    await page.request.delete(`${BASE}/api/stacks/${s}?data=1`, { headers: H, timeout: 120000 }).catch(() => {});
  }

  try {
    await openPage(page, `${BASE}/`);
    // 1. Dashboard has unified "Create your own" action
    const cyoBtn = page.getByRole('button', { name: /Create your own/i }).first();
    const hasCyo = await cyoBtn.isVisible().catch(() => false);
    note('dashboard-create-your-own', hasCyo, `Dashboard shows "Create your own" button=${hasCyo}`);

    // 2. Open Compose stack draft via #/stacks/new
    await openPage(page, `${BASE}/#/stacks/new`);
    await page.locator('#draft-stack-name').waitFor({ timeout: 10000 });
    const defaultName = await page.locator('#draft-stack-name').inputValue();
    const friendlyName = /^[a-z]+-[a-z]+(?:-\d+)?$/.test(defaultName) && !/^stack-\d+$/.test(defaultName);
    note('friendly-default-name', friendlyName, `default compose name="${defaultName}"`);

    // 3. Monogram skips first vowel ("bafe" -> "Bf")
    await page.locator('#draft-stack-name').fill('bafe');
    await sleep(150);
    const monoText = (await page.locator('button[aria-label="Choose icon"]').first().innerText()).trim();
    note('monogram-vowel-skip', monoText === 'Bf', `monogram for "bafe" = "${monoText}"`);

    // 4. Start after creating toggle defaults ON, toggling OFF changes button to "Create stopped"
    const draftSwitch = page.locator('[data-draft-start-after-create] button[role="switch"]').first();
    const initialChecked = await draftSwitch.getAttribute('aria-checked');
    const createBtnBefore = (await page.locator('button:has-text("Create stack")').first().innerText().catch(() => '')).trim();
    await draftSwitch.click();
    await sleep(150);
    const afterChecked = await draftSwitch.getAttribute('aria-checked');
    const stoppedBtn = page.getByRole('button', { name: /^Create stopped$/i }).first();
    const stoppedVisible = await stoppedBtn.isVisible().catch(() => false);
    note(
      'compose-start-toggle',
      initialChecked === 'true' && createBtnBefore === 'Create stack' && afterChecked === 'false' && stoppedVisible,
      `before=${initialChecked}/${createBtnBefore} after=${afterChecked}/CreateStopped=${stoppedVisible}`,
    );

    // 5. Save Compose stack stopped and verify state.desired_state == stopped
    await page.locator('#draft-stack-name').fill(STACK_COMPOSE);
    await page.screenshot({ path: `${out}/01-compose-draft.png` });
    await stoppedBtn.click();
    await page.waitForURL(new RegExp(`#/stacks/${STACK_COMPOSE}`), { timeout: 15000 });
    await sleep(1000);
    const stCompose = await (await page.request.get(`${BASE}/api/stacks/${STACK_COMPOSE}`)).json();
    note(
      'compose-created-stopped',
      stCompose?.state?.desired_state === 'stopped' && stCompose?.status?.state !== 'running',
      `desired_state=${stCompose?.state?.desired_state} status=${stCompose?.status?.state}`,
    );

    // 6. Switch to Create your own -> Jail/Container and test Start after creating OFF
    await openPage(page, `${BASE}/#/jails/new`);
    await page.locator('#cj-name').waitFor({ timeout: 10000 });
    const jailSwitch = page.locator('[data-jail-start-after-create] button[role="switch"]').first();
    const jailInitial = await jailSwitch.getAttribute('aria-checked');
    const openShellBtn = await page.getByRole('button', { name: /Create & open shell/i }).isVisible().catch(() => false);
    await jailSwitch.click();
    await sleep(150);
    const jailAfter = await jailSwitch.getAttribute('aria-checked');
    const jailStoppedBtn = page.getByRole('button', { name: /Create stopped/i }).first();
    const jailStoppedVis = await jailStoppedBtn.isVisible().catch(() => false);
    note(
      'jail-start-toggle',
      jailInitial === 'true' && openShellBtn && jailAfter === 'false' && jailStoppedVis,
      `before=${jailInitial}/openShell=${openShellBtn} after=${jailAfter}/stopped=${jailStoppedVis}`,
    );

    // Pick a fast local/alpine base and create stopped
    await page.locator('#cj-base').click();
    await page.getByRole('menuitemradio', { name: /Custom image/ }).click();
    const customImg = LINUX ? 'docker.io/library/alpine:3.21' : 'ghcr.io/daemonless/base:15';
    await page.getByPlaceholder(/docker\.io|ghcr\.io/).fill(customImg);
    await page.locator('#cj-name').fill(STACK_JAIL);
    await page.screenshot({ path: `${out}/02-jail-stopped-form.png` });
    await jailStoppedBtn.click();

    await page.waitForURL(new RegExp(`#/stacks/${STACK_JAIL}`), { timeout: 120000 });
    await sleep(1200);
    const stJail = await (await page.request.get(`${BASE}/api/stacks/${STACK_JAIL}`)).json();
    const shellOpen = await page.locator('[data-shell-tab="1"]').isVisible().catch(() => false);
    note(
      'jail-created-stopped',
      stJail?.state?.persistent_jail === true && stJail?.state?.desired_state === 'stopped' && !shellOpen,
      `persistent=${stJail?.state?.persistent_jail} desired=${stJail?.state?.desired_state} status=${stJail?.status?.state} shellOpen=${shellOpen}`,
    );
    await page.screenshot({ path: `${out}/03-jail-created-stopped.png` });
  } catch (e) {
    note('run', false, e.message.split('\n')[0]);
  } finally {
    for (const s of [STACK_COMPOSE, STACK_JAIL]) {
      await page.request.delete(`${BASE}/api/stacks/${s}?data=1`, { headers: H, timeout: 120000 }).catch(() => {});
    }
    await b.close();
  }
})();
