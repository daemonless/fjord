// Networks page: idle full edit, expandable attached-apps list, safe-while-attached
// guards, and pinned-IP conflict protection through the real Edit modal.
// needs: freebsd lanlab
const { chromium } = require('playwright-core');
const { BASE, sleep, note, signedIn, openPage } = require('./session');

const NET = 't-netedit-net';
const STACK = 't-netedit';

const api = async (page, path, opts = {}) => {
  const r = await page.request.fetch(BASE + path, {
    ...opts,
    headers: { Origin: BASE, 'Content-Type': 'application/json', ...(opts.headers || {}) },
  });
  let body = null;
  const text = await r.text();
  try { body = JSON.parse(text); } catch { body = text; }
  return { status: r.status(), ok: r.ok(), body };
};

(async () => {
  const b = await chromium.launch({ args: ['--no-sandbox', '--disable-setuid-sandbox'] });
  const page = await (await b.newContext(signedIn({ viewport: { width: 1400, height: 1100 } }))).newPage();
  page.setDefaultTimeout(20000);
  const errors = [];
  page.on('pageerror', (e) => errors.push(e.message));

  try {
    // 1. Idle network: full edit via Edit modal.
    await openPage(page, BASE + '/#/networks');
    const editBtn = page.locator(`[data-network-edit="${NET}"]`);
    await editBtn.waitFor();
    await editBtn.click();
    const dialog = page.getByRole('dialog', { name: `Edit ${NET}` });
    await dialog.waitFor();

    const idleUnlocked =
      !(await dialog.locator('#edit-parent').isDisabled()) &&
      !(await dialog.locator('#edit-mode').isDisabled()) &&
      !(await dialog.locator('#edit-subnet').isDisabled());
    note('idle Edit modal unlocks bridge, mode, and IPv4 subnet', idleUnlocked, `unlocked=${idleUnlocked}`);

    await dialog.locator('#edit-rend').fill('10.99.0.240');
    await dialog.locator('#edit-s6').fill('fd00:99::/64');
    await dialog.locator('#edit-gw6').fill('fd00:99::1');
    await dialog.locator('#edit-mtu').fill('1420');
    await dialog.getByRole('button', { name: 'Save changes', exact: true }).click();
    await dialog.waitFor({ state: 'detached' });
    await sleep(600);

    const nets1 = (await api(page, '/api/networks')).body || [];
    const n1 = nets1.find((n) => n.name === NET);
    note(
      'idle full edit persists pool end, IPv6 segment, and MTU',
      n1?.rangeEnd === '10.99.0.240' && n1?.subnet6 === 'fd00:99::/64' && n1?.gateway6 === 'fd00:99::1' && n1?.mtu === 1420 && n1?.editable === 'full',
      n1 ? `rangeEnd=${n1.rangeEnd} s6=${n1.subnet6} gw6=${n1.gateway6} mtu=${n1.mtu} editable=${n1.editable}` : 'missing',
    );

    // 2. Attach a stack with a pinned IPv4 on NET and verify the expandable apps list.
    const compose = [
      `name: ${STACK}`,
      'services:',
      '  app:',
      '    image: ghcr.io/daemonless/openspeedtest:latest',
      '    networks:',
      `      ${NET}:`,
      '        ipv4_address: 10.99.0.50',
      'networks:',
      `  ${NET}:`,
      '    external: true',
      '',
    ].join('\n');
    const created = await api(page, `/api/stacks/${STACK}/save`, {
      method: 'POST',
      data: JSON.stringify({ compose, env: '' }),
    });
    note('create stack attached with pinned IP 10.99.0.50', created.ok, `HTTP ${created.status}`);

    await openPage(page, BASE + '/?t=' + Date.now() + '#/networks');
    const toggle = page.locator(`[data-network-users-toggle="${NET}"]`);
    await toggle.waitFor();
    const pillText = (await toggle.innerText()).trim();
    note('attached count pill replaces raw container chips', /1 app/.test(pillText), `"${pillText}"`);

    await toggle.click();
    const userList = page.locator(`[data-network-users="${NET}"]`);
    await userList.waitFor();
    const listText = await userList.innerText();
    const stackHref = await userList.locator('a').first().getAttribute('href');
    await page.screenshot({ path: '/out/network-edit-expanded.png', fullPage: true });
    note(
      'expanded list shows clickable stack link, pinned IP, and badges',
      stackHref === `#/stacks/${STACK}` && /10\.99\.0\.50/.test(listText) && /pinned/.test(listText) && /stopped/.test(listText),
      `href=${stackHref}; text="${listText.replace(/\s+/g, ' ').trim()}"`,
    );

    // 3. Safe-while-attached Edit modal guards and pinned-IP conflict refusal.
    await page.locator(`[data-network-edit="${NET}"]`).click();
    await dialog.waitFor();
    const bannerText = await dialog.innerText();
    const breakingLocked =
      (await dialog.locator('#edit-parent').isDisabled()) &&
      (await dialog.locator('#edit-mode').isDisabled()) &&
      (await dialog.locator('#edit-subnet').isDisabled()) &&
      !(await dialog.locator('#edit-gw').isDisabled()) &&
      !(await dialog.locator('#edit-mtu').isDisabled());
    await page.screenshot({ path: '/out/network-edit-safe-modal.png', fullPage: true });
    note(
      'safe mode locks bridge/mode/IPv4 subnet while keeping gateway and MTU editable',
      breakingLocked && /Bridge, address mode, and IPv4 subnet are locked/.test(bannerText),
      `breakingLocked=${breakingLocked}`,
    );

    // Attempt gateway collision with the stack's pinned IP (10.99.0.50) -> 409 inline error.
    await dialog.locator('#edit-gw').fill('10.99.0.50');
    await dialog.getByRole('button', { name: 'Save changes', exact: true }).click();
    await dialog.locator('.text-fjord-danger').waitFor({ timeout: 10000 });
    const errText = (await dialog.locator('.text-fjord-danger').innerText()).trim();
    note('pinned IP colliding with new gateway is rejected inline', /10\.99\.0\.50/.test(errText) && /gateway/i.test(errText), `"${errText}"`);

    // Fix gateway back and apply a safe MTU change while attached.
    await dialog.locator('#edit-gw').fill('10.99.0.1');
    await dialog.locator('#edit-mtu').fill('1450');
    await dialog.getByRole('button', { name: 'Save changes', exact: true }).click();
    await dialog.waitFor({ state: 'detached' });
    await sleep(600);

    const nets2 = (await api(page, '/api/networks')).body || [];
    const n2 = nets2.find((n) => n.name === NET);
    note('safe edit saves MTU while app is attached', n2?.mtu === 1450 && n2?.editable === 'safe', n2 ? `mtu=${n2.mtu} editable=${n2.editable}` : 'missing');

    // Direct API guard: changing IPv4 subnet while attached returns 409.
    const badSubnet = await api(page, `/api/networks/${NET}?engine=podman`, {
      method: 'PUT',
      data: JSON.stringify({ subnet: '10.98.0.0/24' }),
    });
    note('backend refuses IPv4 subnet change while attached (409)', badSubnet.status === 409, `HTTP ${badSubnet.status}: ${badSubnet.body}`);

    // 4. Deleting the stack restores full editability and removes the apps pill.
    const delRes = await api(page, `/api/stacks/${STACK}?data=1`, { method: 'DELETE' });
    note('delete test stack', delRes.ok, `HTTP ${delRes.status}`);
    await openPage(page, BASE + '/?t=' + Date.now() + '#/networks');
    const pillGone = (await page.locator(`[data-network-users-toggle="${NET}"]`).count()) === 0;
    const nets3 = (await api(page, '/api/networks')).body || [];
    const n3 = nets3.find((n) => n.name === NET);
    note('idle again: pill hidden and network back to full edit', pillGone && n3?.editable === 'full', `pillGone=${pillGone} editable=${n3?.editable}`);

    note('no exception on the page', errors.length === 0, errors[0] || 'none');
  } catch (e) {
    note('run', false, e.message.split('\n')[0]);
    await page.screenshot({ path: '/out/network-edit-error.png', fullPage: true }).catch(() => {});
  } finally {
    await api(page, `/api/stacks/${STACK}?data=1`, { method: 'DELETE' }).catch(() => {});
    await b.close();
  }
})();
