// Real-browser acceptance driver for the isolated cross-workspace Web QA stack.
//
// Safety invariants:
// - No request interception, page.route mocks, or synthetic auth/localStorage
//   injection: login, scope selection, and chat use the live frontend + backend.
// - Credentials arrive via stdin JSON from the Python wrapper and are never
//   written to receipts, screenshots, stdout, or disk.
// - Only sanitized metadata (path without query, statuses, elapsed timings,
//   DOM text/reference titles) is emitted.
import { createRequire } from 'node:module';
import { existsSync, mkdirSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);

function readStdin() {
  return new Promise((resolve, reject) => {
    let data = '';
    process.stdin.setEncoding('utf8');
    process.stdin.on('data', (chunk) => { data += chunk; });
    process.stdin.on('end', () => resolve(data));
    process.stdin.on('error', reject);
  });
}

function loadPlaywright() {
  const require = createRequire(import.meta.url);
  const candidates = [
    process.env.PLAYWRIGHT_CORE_PATH,
    path.resolve(__dirname, '../../frontend/node_modules/playwright-core/index.js'),
  ].filter(Boolean);
  for (const candidate of candidates) {
    if (existsSync(candidate)) {
      return require(candidate);
    }
  }
  throw new Error('playwright-core not found at expected frontend/node_modules path');
}

function resolveBrowserExecutable() {
  const candidates = [
    process.env.CHROME_PATH,
    'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe',
    'C:/Program Files/Microsoft/Edge/Application/msedge.exe',
    '/usr/bin/google-chrome',
    '/usr/bin/chromium',
  ].filter(Boolean);
  return candidates.find((p) => existsSync(p));
}

function sanitizePath(rawUrl) {
  try {
    const parsed = new URL(rawUrl);
    return parsed.pathname;
  } catch {
    return '<invalid-url>';
  }
}

async function main() {
  const raw = await readStdin();
  const cfg = JSON.parse(raw);
  const origin = String(cfg.origin || '').replace(/\/$/, '');
  if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(origin)) {
    throw new Error('Browser driver only permits verified loopback origin');
  }
  const outputDir = cfg.output_dir;
  if (!outputDir) throw new Error('output_dir required');
  mkdirSync(outputDir, { recursive: true });

  const startedAt = Date.now();
  const receipt = {
    schema_version: 'cross-workspace-live-browser.v1',
    status: 'FAIL',
    started_at: new Date().toISOString(),
    source_sha: cfg.source_sha,
    origin_kind: 'loopback-verified-frontend',
    browser: 'msedge-chromium-headless',
    mock_routes_used: false,
    synthetic_auth_used: false,
    steps: {},
    screenshots: [],
    network: [],
    page_errors: [],
    console_errors: [],
  };
  const screenshots = [];
  const network = [];
  const pageErrors = [];
  const consoleErrors = [];
  const consoleErrorDetails = [];
  let browser;
  let context;
  let page;

  const shot = async (name) => {
    const file = path.join(outputDir, name);
    // Screenshots over the SSH loopback tunnel can take a while for a large SPA
    // page; allow a generous timeout and disable CSS animations.
    const opts = { path: file, fullPage: false, animations: 'disabled', timeout: 90000 };
    try {
      await page.screenshot(opts);
    } catch {
      await page.screenshot(opts);
    }
    screenshots.push(name);
    receipt.screenshots = screenshots;
    return file;
  };

  const recordStep = (name, passed, details = {}) => {
    receipt.steps[name] = { passed, ...details };
    if (!passed) {
      throw new Error(`step failed: ${name}`);
    }
  };

  let currentStep = 'setup';
  try {
    const { chromium } = loadPlaywright();
    const executablePath = resolveBrowserExecutable();
    if (!executablePath) throw new Error('No local Chromium/Edge executable found');
    receipt.browser_executable_resolved = true;
    browser = await chromium.launch({
      executablePath,
      headless: true,
      args: [
        '--no-sandbox',
        '--disable-dev-shm-usage',
        '--disable-proxy',
        '--disable-gpu',
      ],
    });
    context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
    // UI language only; no auth or state injection.
    await context.addInitScript(() => {
      try {
        if (!localStorage.getItem('locale')) localStorage.setItem('locale', 'en-US');
      } catch {}
    });
    page = await context.newPage();
    page.on('pageerror', (err) => pageErrors.push(String(err.message || err).slice(0, 300)));
    page.on('console', async (msg) => {
      if (msg.type() !== 'error') return;
      const text = msg.text().slice(0, 600);
      consoleErrors.push(text.slice(0, 300));
      // Record sanitized console location and stack frames (pathname only,
      // no query/credentials) so product console errors can be traced to a
      // concrete built module instead of being dismissed as benign.
      const loc = msg.location();
      let location = null;
      if (loc && loc.url) {
        let urlPath = '<invalid-url>';
        try { urlPath = new URL(loc.url).pathname; } catch {}
        location = { url_path: urlPath, line: loc.lineNumber, column: loc.columnNumber };
      }
      const frames = [];
      for (const arg of msg.args()) {
        // Error/object handles cannot be jsonValue()'d; evaluate a sanitized
        // stack string inside the page. Only stack text (asset paths + lines)
        // is retained, never credentials or DOM.
        try {
          const stack = await arg.evaluate((v) => {
            if (v && typeof v === 'object' && typeof v.stack === 'string') return v.stack;
            return null;
          });
          if (stack) frames.push(String(stack).slice(0, 1600));
        } catch {}
      }
      consoleErrorDetails.push({ text, location, stack_excerpts: frames.slice(0, 3) });
    });
    page.on('response', (resp) => {
      try {
        const url = new URL(resp.url());
        if (url.pathname.startsWith('/api/v1/')) {
          network.push({
            method: resp.request().method(),
            path: url.pathname,
            status: resp.status(),
          });
        }
      } catch {}
    });

    currentStep = 'login';
    await page.goto(origin + '/login', { waitUntil: 'domcontentloaded', timeout: 45000 });
    await page.locator('input[autocomplete="email"]').waitFor({ state: 'visible', timeout: 30000 });
    await shot('01-login-page.png');
    await page.locator('input[autocomplete="email"]').fill(cfg.email);
    await page.locator('input[autocomplete="current-password"]').fill(cfg.password);
    await page.locator('button.submit-button').click();
    await page.waitForFunction(() => !window.location.pathname.startsWith('/login'), null, { timeout: 45000 });
    await page.waitForLoadState('domcontentloaded');
    recordStep('login', true, { landed_path: sanitizePath(page.url()), elapsed_ms: Date.now() - startedAt });

    currentStep = 'open-composer';
    await page.goto(origin + '/platform/creatChat', { waitUntil: 'domcontentloaded', timeout: 45000 });
    const trigger = page.locator('button.scope-selector-trigger');
    await trigger.waitFor({ state: 'visible', timeout: 30000 });
    await shot('02-composer.png');
    recordStep('open_composer', true, { path: sanitizePath(page.url()) });

    // The product's built-in newcomer tour is a real modal; dismiss it through
    // its own Skip/close control (normal user action, no state injection).
    let guideDismissed = false;
    const dismissNewcomerGuide = async () => {
      for (let attempt = 0; attempt < 8; attempt++) {
        const skip = page.locator('.guide .guide__skip, .guide .guide__close');
        if ((await skip.count()) > 0 && (await skip.first().isVisible().catch(() => false))) {
          await skip.first().click({ timeout: 5000 }).catch(() => {});
          guideDismissed = true;
          await page.waitForTimeout(300);
          continue;
        }
        if (attempt >= 2) break;
        await page.waitForTimeout(300);
      }
      receipt.guide_dismissed_via_ui = guideDismissed;
    };
    await page.waitForTimeout(800);
    await dismissNewcomerGuide();

    currentStep = 'open-scope-popover';
    await trigger.click();
    const popover = page.locator('.scope-popover');
    await popover.waitFor({ state: 'visible', timeout: 15000 });
    await page.waitForFunction(() => {
      const pop = document.querySelector('.scope-popover');
      if (!pop) return false;
      return pop.querySelectorAll('.scope-kb-group').length > 0 || !!pop.querySelector('[role="alert"]');
    }, null, { timeout: 20000 });
    const popoverText = await popover.innerText();
    const groupTitles = await popover.locator('.scope-kb-group__title').allInnerTexts();
    const expectedNames = cfg.workspace_names || {};
    const present = {};
    const absent = {};
    for (const [key, name] of Object.entries(expectedNames)) {
      if (name && popoverText.includes(name)) present[key] = true;
    }
    for (const key of ['D']) {
      const name = expectedNames[key];
      absent[key] = !(name && popoverText.includes(name));
    }
    const abcPresent = ['A', 'B', 'C'].every((key) => present[key] === true);
    recordStep('catalog_scope_visibility', abcPresent && absent.D === true, {
      expected_workspace_keys: Object.keys(expectedNames),
      abc_present_in_popover: present,
      d_absent_in_popover: absent,
      group_titles_count: groupTitles.length,
      group_titles: groupTitles,
    });
    await shot('03-scope-popover.png');

    currentStep = 'selected-empty-error';
    const selectedRadio = popover.getByRole('radio', { name: /Selected workspaces|指定工作空间/ });
    await selectedRadio.click();
    const checkLabels = popover.locator('label.scope-check-item');
    await page.waitForFunction(() => {
      const pop = document.querySelector('.scope-popover');
      return !!pop && pop.querySelectorAll('label.scope-check-item').length > 0;
    }, null, { timeout: 15000 });
    const wsName = (key) => expectedNames[key];
    const labelFor = (key) => {
      const name = wsName(key);
      return popover.locator('label.scope-check-item').filter({
        has: page.locator(`.scope-check-item__name[title="${name}"]`),
      });
    };
    const beforeUncheck = await checkLabels.count();
    // Selected mode pre-selects the current workspace (A). Toggle it off to
    // exercise the fail-closed empty-selection validation.
    await labelFor('A').click();
    await page.waitForFunction(() => {
      const trig = document.querySelector('button.scope-selector-trigger');
      return !!trig && trig.classList.contains('is-error');
    }, null, { timeout: 10000 });
    const alertText = (await popover.locator('[role="alert"]').first().innerText()).trim();
    const alertEmptyOk = /Select at least one workspace before sending|请至少选择一个工作空间后再发送/.test(alertText);
    const triggerHasError = await trigger.evaluate((el) => el.classList.contains('is-error'));
    // Sending must be blocked while scope is invalid.
    const textarea = page.locator('.answers-input textarea').first();
    if (cfg.query) {
      await textarea.fill(cfg.query);
    } else {
      await textarea.fill('Controlled scope validation input');
    }
    await page.waitForTimeout(300);
    const sendBtn = page.locator('button[data-guide="chat-send"]');
    const sendDisabledWhenEmpty = await sendBtn.isDisabled();
    await shot('04-selected-empty-error.png');
    recordStep('selected_empty_error_and_send_blocked', alertEmptyOk && triggerHasError && sendDisabledWhenEmpty, {
      alert_text: alertText,
      trigger_has_error_class: triggerHasError,
      send_disabled_when_selected_empty: sendDisabledWhenEmpty,
      membership_checkbox_count: beforeUncheck,
    });

    currentStep = 'select-workspaces';
    await labelFor('A').click();
    await labelFor('B').click();
    await labelFor('C').click();
    await page.waitForFunction(() => {
      const pop = document.querySelector('.scope-popover');
      if (!pop) return false;
      const items = Array.from(pop.querySelectorAll('label.scope-check-item'));
      return items.length >= 3 && items.filter((el) => el.classList.contains('checked')).length >= 3;
    }, null, { timeout: 10000 });
    const selectedChecked = await popover.locator('label.scope-check-item.checked .scope-check-item__name').allInnerTexts();
    const triggerLabel = (await trigger.innerText()).trim();
    await shot('05-scope-selected-abc.png');
    recordStep('select_abc_scope', selectedChecked.length === 3, {
      selected_workspace_names: selectedChecked,
      trigger_label: triggerLabel,
    });

    if (!cfg.query) {
      // Close popover without sending; selector-only checkpoint.
      await page.keyboard.press('Escape');
      receipt.status = 'PASS';
      receipt.chat = {
        executed: false,
        status: 'NOT_RUN',
        reason: 'selector-only invocation (no query supplied); no model call issued',
      };
    } else {
      currentStep = 'send-scoped-chat';
      // Close the popover so the send button is unobstructed.
      await page.keyboard.press('Escape');
      await popover.waitFor({ state: 'hidden', timeout: 5000 }).catch(() => {});
      await dismissNewcomerGuide();
      await textarea.fill(cfg.query);
      await page.waitForFunction(() => {
        const btn = document.querySelector('button[data-guide="chat-send"]');
        return !!btn && !btn.disabled;
      }, null, { timeout: 10000 });
      await shot('06-before-send.png');
      const sendStart = Date.now();
      await sendBtn.click();
      await page.waitForFunction(() => window.location.pathname.startsWith('/platform/chat/'), null, { timeout: 30000 });
      const chatPath = sanitizePath(page.url());
      await page.waitForFunction(() => {
        const bots = Array.from(document.querySelectorAll('.bot_msg'));
        const last = bots[bots.length - 1];
        if (!last) return false;
        const md = last.querySelector('.markdown-content');
        const text = md ? (md.innerText || '').trim() : '';
        const waiting = !!document.querySelector('.chat-global-wait');
        return text.length > 0 && !waiting;
      }, null, { timeout: 180000 });
      // Allow typewriter/toolbar completion to settle briefly.
      await page.waitForTimeout(1500);
      const answerText = await page.evaluate(() => {
        const bots = Array.from(document.querySelectorAll('.bot_msg'));
        const last = bots[bots.length - 1];
        const md = last ? last.querySelector('.markdown-content') : null;
        return md ? (md.innerText || '').trim() : '';
      });
      const refTitles = await page.locator('.bot_msg .refer .doc-group-title').allInnerTexts().catch(() => []);
      const refText = await page.locator('.bot_msg .refer').last().innerText().catch(() => '');
      await shot('07-chat-answer.png');
      const sendElapsed = Date.now() - sendStart;
      recordStep('send_scoped_chat', answerText.length > 0, {
        chat_path: chatPath,
        elapsed_ms: sendElapsed,
        answer_chars: answerText.length,
        references_group_count: refTitles.length,
      });
      receipt.chat = {
        executed: true,
        status: 'PASS',
        chat_path: chatPath,
        elapsed_ms: sendElapsed,
        answer_text: answerText.slice(0, 4000),
        reference_group_titles: refTitles,
        references_text_excerpt: refText.slice(0, 1500),
      };
      receipt.status = 'PASS';
    }
  } catch (err) {
    receipt.status = 'FAIL';
    receipt.failure = {
      step: currentStep,
      message: String(err && err.message ? err.message : err).slice(0, 600),
    };
    if (page) {
      try {
        await shot(`failure-${currentStep}.png`);
      } catch {}
    }
  } finally {
    receipt.screenshots = screenshots;
    receipt.page_errors = pageErrors.slice(0, 20);
    receipt.console_errors = consoleErrors.slice(0, 20);
    receipt.console_error_details = consoleErrorDetails.slice(0, 20);
    receipt.network = network.slice(-80);
    receipt.total_ms = Date.now() - startedAt;
    receipt.finished_at = new Date().toISOString();
    try { await context?.close(); } catch {}
    try { await browser?.close(); } catch {}
  }

  const receiptPath = path.join(outputDir, 'browser-receipt.json');
  writeFileSync(receiptPath, JSON.stringify(receipt, null, 2) + '\n', 'utf8');
  process.stdout.write(JSON.stringify({
    status: receipt.status,
    receipt_path: receiptPath,
    steps: Object.fromEntries(Object.entries(receipt.steps).map(([k, v]) => [k, v.passed])),
    screenshots,
    chat: receipt.chat ? { executed: receipt.chat.executed, status: receipt.chat.status } : null,
    failure: receipt.failure || null,
  }) + '\n');
  process.exit(receipt.status === 'PASS' ? 0 : 1);
}

main().catch((err) => {
  process.stdout.write(JSON.stringify({ status: 'FAIL', failure: String(err && err.message ? err.message : err).slice(0, 500) }) + '\n');
  process.exit(1);
});
