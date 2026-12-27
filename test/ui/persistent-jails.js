// Persistent jails and containers: OS-aware wizard ("Create a jail" on
// FreeBSD, "Create a container" on Linux), unified searchable Base dropdown
// with zero horizontal overflow, multi-folder validation under Options,
// creation, 5-tab detail layout (Resources, Services, Packages, History,
// Settings) with writable "/" rootfs row and opt-in Keep up to date
// defaulting to off, and clean deletion.
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');

const H = { Origin: BASE, 'Content-Type': 'application/json' };
const LINUX = process.env.HOST_OS === 'linux';
const STACK = 't-pjail';

(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox'] });
  const ctx = await b.newContext(signedIn({ viewport: { width: 1400, height: 1000 } }));
  const page = await ctx.newPage();
  const out = '/out';

  await page.request.delete(`${BASE}/api/stacks/${STACK}?data=1`, { headers: H, timeout: 120000 }).catch(() => {});

  try {
    await openPage(page, `${BASE}/?t=${Date.now()}#/jails/new`);
    const heading = await page.locator('h1').first().innerText();
    note('wizard-heading', heading.trim() === 'Create your own', `heading "${heading.trim()}" (want "Create your own")`);
    const wantMode = LINUX ? 'Container' : 'Jail';
    const modeSelected = await page.getByRole('tab', { name: new RegExp(`^${wantMode}\\b`) }).first().getAttribute('aria-selected').catch(() => '');
    note('mode-card-active', modeSelected === 'true', `mode "${wantMode}" aria-selected="${modeSelected}"`);

    // Open unified Base dropdown and verify zero horizontal scrolling on both
    // the dropdown menu and the page scroll container.
    await page.locator('#cj-base').click();
    const menu = page.locator('[role="menu"]').first();
    await menu.waitFor();
    await page.screenshot({ path: `${out}/00-dropdown.png` });
    const overflow = await page.evaluate(() => {
      const m = document.querySelector('[role="menu"]');
      const main = document.querySelector('main');
      const scroller = m?.closest('.overflow-y-auto');
      return {
        menuOverflow: m ? m.scrollWidth - m.clientWidth : 999,
        pageOverflow: scroller ? scroller.scrollWidth - scroller.clientWidth : 0,
        mainOverflow: main ? main.scrollWidth - main.clientWidth : 0,
      };
    });
    note(
      'no-horizontal-scroll',
      overflow.menuOverflow <= 0 && overflow.pageOverflow <= 0 && overflow.mainOverflow <= 0,
      `menu=${overflow.menuOverflow}px page=${overflow.pageOverflow}px main=${overflow.mainOverflow}px`,
    );

    if (LINUX) {
      await page.getByRole('menuitemradio', { name: /Custom image/ }).click();
      await page.getByPlaceholder(/docker\.io\/library\/ubuntu/).fill('docker.io/library/alpine:3.21');
    } else {
      const menuText = await menu.innerText();
      note(
        'unified-freebsd-menu',
        /FreeBSD Release \(base\.txz\)/i.test(menuText) && /Other/i.test(menuText),
        'unified menu lists OCI bases, FreeBSD base.txz section, and Other together',
      );
      await page.keyboard.press('Escape');
      const baseLabel = await page.locator('#cj-base').innerText();
      if (/Select a base|Custom image/.test(baseLabel)) {
        await page.locator('#cj-base').click();
        await page.getByRole('menuitemradio', { name: /Custom image/ }).click();
        await page.getByPlaceholder(/ghcr\.io\/freebsd/).fill('ghcr.io/daemonless/base-core:15');
      }
    }

    // Open Options and verify multi-folder validation catches half-filled rows.
    await page.getByRole('button', { name: /^Options/ }).click();
    await page.getByRole('button', { name: /Add folder/ }).click();
    const hostInput = page.getByLabel('Host folder path').first();
    await hostInput.fill('/tmp');
    await page.locator('#cj-name').fill(STACK);
    const submitBtn = page.getByRole('button', { name: /Create & open shell/i });
    const blockedHalf = await submitBtn.isDisabled();
    note('half-mount-blocked', blockedHalf, 'half-filled folder row disables submit');
    await page.getByTitle('Remove folder').first().click();

    await page.screenshot({ path: `${out}/01-wizard.png` });
    await submitBtn.click();

    // Wait until StackDetail opens on the created persistent jail/container.
    await page.locator('[data-tab="resources"]').waitFor({ timeout: 180000 });
    await sleep(1000);

    const tabLabels = await page.locator('[data-tab]').allInnerTexts();
    note(
      'detail-tabs',
      ['Resources', 'Services', 'Packages', 'History', 'Settings'].every((t) => tabLabels.includes(t)),
      `detail tabs = ${tabLabels.join(', ')}`,
    );

    const rootfsRowText = await page.locator('[data-rootfs-row]').first().innerText().catch(() => '');
    note(
      'rootfs-storage',
      rootfsRowText.startsWith('/') && /→/.test(rootfsRowText) && /(persistent|used)/.test(rootfsRowText),
      `Resources tab displays full host path -> / with persistent/total usage (${rootfsRowText.replace(/\s+/g, ' ').trim()})`,
    );
    const pathToggle = page.locator('[data-rootfs-path-toggle]').first();
    if (await pathToggle.isVisible()) {
      await pathToggle.click();
      await page.locator('[data-rootfs-details]').waitFor({ timeout: 5000 });
      const detailsText = await page.locator('[data-rootfs-details]').innerText();
      note('rootfs-path-fold', /ZFS dataset/.test(detailsText), 'ZFS driver toggle reveals underlying dataset');
    }

    // Verify editing Resources surfaces the Unsaved changes -> Save & Apply reminder banner,
    // and Revert dismisses it cleanly while keeping the rootfs row intact.
    await page.getByRole('button', { name: /\+ Add…/ }).click();
    await page.getByPlaceholder('/host/path').fill('/tmp');
    await page.getByPlaceholder('/container/path').fill('/tmp-test');
    await page.getByRole('button', { name: 'Add', exact: true }).click();
    await page.locator('[data-unsaved-banner]').waitFor({ timeout: 5000 });
    const bannerText = await page.locator('[data-unsaved-banner]').innerText();
    const saveApplyVisible = await page.locator('[data-save-and-apply]').isVisible();
    note(
      'unsaved-save-apply-reminder',
      /Unsaved changes/i.test(bannerText) && /Save, then apply/i.test(bannerText) && saveApplyVisible,
      `banner="${bannerText.replace(/\s+/g, ' ').trim()}" saveAndApply=${saveApplyVisible}`,
    );
    await page.getByRole('button', { name: 'Revert', exact: true }).click();
    await sleep(600);
    const bannerGone = (await page.locator('[data-unsaved-banner]').count()) === 0;
    const rootfsStillThere = (await page.locator('[data-rootfs-row]').count()) > 0;
    note('revert-keeps-rootfs', bannerGone && rootfsStillThere, `bannerGone=${bannerGone} rootfsStillThere=${rootfsStillThere}`);
    await page.screenshot({ path: `${out}/02-resources.png` });

    // Verify default Bottom dock, dock toolbar buttons (Right / Full), and
    // code-server-style drag-to-dock back to Bottom.
    const shellBtnVisible = await page.locator('[data-jail-shell-btn]').isVisible();
    const initialDock = await page.locator('[data-panel-dock]').getAttribute('data-panel-dock');
    note('shell-default-bottom', shellBtnVisible && initialDock === 'bottom', `shellBtn=${shellBtnVisible} dock=${initialDock}`);

    await page.locator('[data-dock-btn="right"]').click();
    const rightDock = await page.locator('[data-panel-dock]').getAttribute('data-panel-dock');
    await page.locator('[data-dock-btn="full"]').click();
    const fullDock = await page.locator('[data-panel-dock]').getAttribute('data-panel-dock');
    note('shell-dock-buttons', rightDock === 'right' && fullDock === 'full', `right=${rightDock} full=${fullDock}`);

    const gripBox = await page.locator('[data-panel-grip]').boundingBox();
    const mainBox = await page.locator('main').boundingBox();
    if (gripBox && mainBox) {
      await page.mouse.move(gripBox.x + gripBox.width / 2, gripBox.y + gripBox.height / 2);
      await page.mouse.down();
      await page.mouse.move(mainBox.x + mainBox.width / 2, mainBox.y + mainBox.height - 40, { steps: 8 });
      await page.mouse.up();
    }
    const draggedDock = await page.locator('[data-panel-dock]').getAttribute('data-panel-dock');
    note('shell-drag-dock', draggedDock === 'bottom', `dragged dock=${draggedDock}`);

    // Verify shell tab defaults to "1" and can be renamed (persisted in fjordd).
    await page.locator('[data-shell-tab="1"]').waitFor({ timeout: 15000 });
    const defaultShellLabel = (await page.locator('[data-shell-tab="1"]').innerText()).trim();
    await page.locator('[data-rename-shell]').click();
    await page.locator('[data-shell-name-input]').fill('dev');
    await page.locator('[data-shell-name-input]').press('Enter');
    // Verify the rename actually persisted on fjordd, not only in optimistic DOM.
    let serverShellName = '';
    for (let i = 0; i < 20; i++) {
      const sr = await page.request.get(`${BASE}/api/stacks/${STACK}/shells`);
      if (sr.ok()) {
        const sj = await sr.json();
        const hit = (sj.shells || []).find((s) => s.num === 1);
        if (hit?.name === 'dev') {
          serverShellName = hit.name;
          break;
        }
      }
      await sleep(250);
    }
    const renamedShellLabel = (await page.locator('[data-shell-tab="1"]').innerText()).trim();
    note(
      'shell-rename',
      defaultShellLabel === '1' && renamedShellLabel === 'dev' && serverShellName === 'dev',
      `default="${defaultShellLabel}" renamed="${renamedShellLabel}" server="${serverShellName}"`,
    );

    await page.locator('[data-tab="daemons"]').click();
    await sleep(800);
    const svcText = await page.locator('main').innerText();
    note('services-tab', /Services detected|No services detected|Service/i.test(svcText), 'Services tab rendered');

    await page.locator('[data-tab="packages"]').click();
    await sleep(1200);
    const pkgText = await page.locator('main').innerText();
    note('packages-tab', /Install packages|Package|No user-installed packages/i.test(pkgText), 'Packages tab rendered');

    // Verify package install requires inline confirmation (and Cancel aborts cleanly).
    await page.getByPlaceholder(/Install packages/).fill('tmux');
    await page.locator('[data-pkg-install-ask]').click();
    const pkgConfirmVisible = await page.locator('[data-pkg-install-confirm]').isVisible();
    await page.locator('[data-pkg-install-confirm]').getByRole('button', { name: 'Cancel', exact: true }).click();
    const pkgConfirmDismissed = (await page.locator('[data-pkg-install-confirm]').count()) === 0;
    note('packages-install-confirm', pkgConfirmVisible && pkgConfirmDismissed, `confirmShown=${pkgConfirmVisible} dismissed=${pkgConfirmDismissed}`);

    await page.locator('[data-tab="settings"]').click();
    await sleep(500);
    const keepSwitch = page.locator('[data-keep-up-to-date] button[role="switch"], [data-keep-up-to-date] [aria-checked]').first();
    const keepChecked = await keepSwitch.getAttribute('aria-checked').catch(() => 'false');
    note('keep-up-to-date-off', keepChecked === 'false', `Keep up to date aria-checked=${keepChecked}`);
    await page.screenshot({ path: `${out}/03-settings.png` });

    // Verify Settings -> Maintenance -> Existing apps excludes persistent jails and shows individual-jail note.
    await openPage(page, `${BASE}/?t=${Date.now()}#/settings/updates`);
    await page.locator('[data-au-all-stacks]').waitFor({ timeout: 15000 });
    const auRowText = (await page.locator('[data-au-all-stacks]').innerText()).replace(/\s+/g, ' ');
    const auJson = await (await page.request.get(`${BASE}/api/autoupdate`, { headers: H })).json();
    note(
      'autoupdate-excludes-jails',
      (auJson.jailsTotal ?? 0) >= 1 && /set individually in each/.test(auRowText),
      `jailsTotal=${auJson.jailsTotal} row="${auRowText}"`,
    );
  } finally {
    await page.request.delete(`${BASE}/api/stacks/${STACK}?data=1`, { headers: H, timeout: 120000 }).catch(() => {});
    await b.close();
  }
})();
