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
    frontend_source_sha: cfg.frontend_source_sha || null,
    selector_only: !cfg.query,
    expected_spaces_source: cfg.expected_spaces ? 'provided-by-wrapper' : null,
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
  const consoleInfoLogs = [];
  const sendResponseBodies = [];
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
      if (msg.type() === 'warning' || msg.type() === 'info') {
        if (consoleInfoLogs.length < 80) {
          consoleInfoLogs.push(`${msg.type()}:${msg.text().slice(0, 300)}`);
        }
        return;
      }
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
    page.on('response', async (resp) => {
      try {
        const url = new URL(resp.url());
        if (url.pathname.startsWith('/api/v1/')) {
          const req = resp.request();
          const entry = {
            method: req.method(),
            path: url.pathname,
            status: resp.status(),
          };
          if (req.method() === 'POST' && url.pathname === '/api/v1/sessions' && sendResponseBodies.length < 10) {
            let bodyExcerpt = '';
            try {
              const text = await resp.text();
              bodyExcerpt = text.slice(0, 800);
            } catch {}
            sendResponseBodies.push({ ...entry, body_excerpt: bodyExcerpt });
            entry.body_excerpt = bodyExcerpt.slice(0, 300);
          }
          network.push(entry);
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
      const readUiDiagnostics = async () => page.evaluate(() => {
        const toastEls = Array.from(document.querySelectorAll(
          '.t-message, .t-message__content, .t-notification, .t-notification__content, [role="alert"]',
        ));
        const toasts = toastEls
          .map((el) => (el.innerText || '').trim())
          .filter((t) => t && !/Select at least one workspace/.test(t))
          .slice(0, 10);
        const btn = document.querySelector('button[data-guide="chat-send"]');
        const pop = document.querySelector('.scope-popover');
        const ta = document.querySelector('.answers-input textarea');
        return {
          pathname: window.location.pathname,
          toasts,
          send_button_present: !!btn,
          send_button_disabled: btn ? !!btn.disabled : null,
          send_button_class: btn ? btn.className : null,
          popover_present: !!pop,
          textarea_chars: ta ? (ta.value || '').length : 0,
          active_element: document.activeElement ? document.activeElement.tagName : null,
        };
      });
      const sendPreState = await readUiDiagnostics();
      const sendStart = Date.now();
      await sendBtn.click();
      const observedToasts = [];
      const sendDiag = {
        pre_click: sendPreState,
        observed_toasts: observedToasts,
        post_click_samples: [],
        retry_via_enter: false,
      };
      // Poll immediately after the click so transient toasts (5s) are captured.
      let navigated = false;
      const navDeadline = sendStart + 30000;
      while (Date.now() < navDeadline) {
        if ((await page.evaluate(() => window.location.pathname)).startsWith('/platform/chat/')) {
          navigated = true;
          break;
        }
        const st = await readUiDiagnostics().catch(() => null);
        if (st) {
          if (sendDiag.post_click_samples.length < 40) {
            sendDiag.post_click_samples.push({ at_ms: Date.now() - sendStart, ...st });
          }
          for (const t of st.toasts) {
            if (!observedToasts.includes(t)) observedToasts.push(t);
          }
        }
        await page.waitForTimeout(250);
      }
      if (!navigated) {
        await shot('failure-send-scoped-chat.png');
        sendDiag.console_info_logs = consoleInfoLogs.slice(-40);
        sendDiag.send_response_bodies = sendResponseBodies;
        sendDiag.console_errors = consoleErrors.slice(-10);
        try {
          writeFileSync(path.join(outputDir, 'send-diagnostics.json'), JSON.stringify(sendDiag, null, 2));
        } catch {}
        receipt.send_diagnostics = sendDiag;
        throw new Error('timed out waiting for /platform/chat/ navigation after send click');
      }
      receipt.send_diagnostics = sendDiag;
      const chatPath = sanitizePath(page.url());
      // Wait for a completed assistant answer in either the agent timeline
      // (.answer-content) or plain markdown (.ai-markdown-template) renderer.
      // The product only renders .answer-toolbar after its completion flag and
      // rendered answer length have caught up.
      await page.waitForFunction(() => {
        const bots = Array.from(document.querySelectorAll('.bot_msg'));
        const last = bots[bots.length - 1];
        if (!last) return false;
        if (document.querySelector('.chat-global-wait')) return false;
        const answer = last.querySelector('.answer-content.markdown-content')
          || last.querySelector('.ai-markdown-template.markdown-content');
        if (!answer || !(answer.innerText || '').trim()) return false;
        return !!last.querySelector('.answer-toolbar') || !!last.querySelector('.agent-step-done');
      }, null, { timeout: 240000 });

      // Wait for the typewriter/stream text to stop changing (bounded).
      const readAnswerFromPage = async () => page.evaluate(() => {
        const bots = Array.from(document.querySelectorAll('.bot_msg'));
        const last = bots[bots.length - 1];
        if (!last) return { text: '', mode: 'none' };
        const agentAnswer = last.querySelector('.answer-content.markdown-content');
        const plainAnswer = last.querySelector('.ai-markdown-template.markdown-content');
        const el = agentAnswer || plainAnswer;
        return {
          text: el ? (el.innerText || '').trim() : '',
          mode: agentAnswer ? 'agent-stream' : plainAnswer ? 'plain-markdown' : 'none',
          hasAnswerToolbar: !!last.querySelector('.answer-toolbar'),
          hasAgentStepDone: !!last.querySelector('.agent-step-done'),
        };
      });
      let answerInfo = await readAnswerFromPage();
      let stableChecks = 0;
      let previousAnswer = '';
      const settleDeadline = Date.now() + 30000;
      while (Date.now() < settleDeadline) {
        if (answerInfo.text && answerInfo.text === previousAnswer) {
          stableChecks += 1;
          if (stableChecks >= 3) break;
        } else {
          stableChecks = 0;
        }
        previousAnswer = answerInfo.text;
        await page.waitForTimeout(500);
        answerInfo = await readAnswerFromPage();
      }
      const answerText = answerInfo.text;

      // Collect inline citations rendered in the final answer.
      const citations = await page.evaluate(() => {
        const bots = Array.from(document.querySelectorAll('.bot_msg'));
        const last = bots[bots.length - 1];
        if (!last) return [];
        const items = [];
        for (const el of last.querySelectorAll('.citation-kb')) {
          items.push({
            kind: 'kb',
            kb_id: el.getAttribute('data-kb-id') || '',
            chunk_id: el.getAttribute('data-chunk-id') || '',
            doc: el.getAttribute('data-doc') || '',
            text: (el.innerText || '').trim().slice(0, 200),
          });
        }
        for (const el of last.querySelectorAll('.citation-web')) {
          items.push({
            kind: 'web',
            url_origin: (() => { try { return new URL(el.getAttribute('data-url') || '').origin; } catch { return ''; } })(),
            text: (el.innerText || '').trim().slice(0, 200),
          });
        }
        return items;
      });

      const refTitles = await page.locator('.bot_msg .refer .doc-group-title').allInnerTexts().catch(() => []);
      const refText = await page.locator('.bot_msg .refer').last().innerText().catch(() => '');
      await shot('07-chat-answer.png');
      const sendElapsed = Date.now() - sendStart;
      recordStep('send_scoped_chat', answerText.length > 0, {
        chat_path: chatPath,
        elapsed_ms: sendElapsed,
        answer_chars: answerText.length,
        answer_mode: answerInfo.mode,
        has_answer_toolbar: answerInfo.hasAnswerToolbar,
        has_agent_step_done: answerInfo.hasAgentStepDone,
        citation_count: citations.length,
        references_group_count: refTitles.length,
      });

      // Capture references through the real reference trigger / citation click.
      currentStep = 'capture-references';
      let references = [];
      let referencePanelTitle = '';
      let referenceSourceView = null;
      let referencePanelOpenedVia = 'none';
      const panel = page.locator('.chat-references-panel');
      try {
        const kbCitation = page.locator('.bot_msg .citation-kb').last();
        if ((await kbCitation.count()) > 0) {
          await kbCitation.click({ timeout: 10000 });
          referencePanelOpenedVia = 'citation-kb-click';
        } else {
          const toolTrigger = page.locator('.bot_msg .reference-trigger').last();
          if ((await toolTrigger.count()) > 0) {
            await toolTrigger.click({ timeout: 10000 });
            referencePanelOpenedVia = 'tool-reference-trigger-click';
          } else {
            const referHeader = page.locator('.bot_msg .refer_header').last();
            if ((await referHeader.count()) > 0) {
              await referHeader.click({ timeout: 10000 });
              referencePanelOpenedVia = 'refer-header-click';
            }
          }
        }
        await panel.waitFor({ state: 'visible', timeout: 15000 });
        await page.waitForTimeout(600);
        // Citation clicks open the original document source view first.
        const sourceTitle = await page.locator('.chat-references-panel .reference-source__title').allInnerTexts().catch(() => []);
        const sourceOrigin = await page.locator('.chat-references-panel .reference-source__origin').allInnerTexts().catch(() => []);
        const sourceStatus = await page.locator('.chat-references-panel .reference-source__status').allInnerTexts().catch(() => []);
        const sourcePreviewChars = await page.evaluate(() => {
          const el = document.querySelector('.chat-references-panel .reference-source__preview');
          return el ? (el.innerText || '').trim().length : 0;
        }).catch(() => 0);
        if (sourceTitle.length > 0 || sourcePreviewChars > 0) {
          await shot('08-reference-source-view.png');
          referenceSourceView = {
            titles: sourceTitle,
            origins: sourceOrigin,
            statuses: sourceStatus,
            preview_chars: sourcePreviewChars,
          };
          // Navigate back to the references list using the UI's own back button.
          const backBtn = page.locator('.chat-references-panel .chat-references-panel__back');
          if ((await backBtn.count()) > 0 && (await backBtn.first().isVisible().catch(() => false))) {
            await backBtn.first().click({ timeout: 10000 });
            await page.waitForTimeout(500);
          }
        }
        await page.waitForFunction(() => {
          const p = document.querySelector('.chat-references-panel');
          if (!p) return false;
          return p.querySelectorAll('.reference-item').length > 0 || !!p.querySelector('.chat-references-panel__empty') || !!p.querySelector('.reference-source__title');
        }, null, { timeout: 15000 }).catch(() => {});
        referencePanelTitle = (await page.locator('.chat-references-panel__title, .chat-references-panel__back').first().innerText().catch(() => '')).trim();
        references = await page.evaluate(() => {
          const p = document.querySelector('.chat-references-panel');
          if (!p) return [];
          return Array.from(p.querySelectorAll('.reference-item')).map((el) => ({
            kind: el.classList.contains('reference-item--web')
              ? 'web'
              : el.classList.contains('reference-item--tool')
                ? 'tool'
                : 'document',
            title: (el.querySelector('.reference-item__title')?.innerText || '').trim().slice(0, 300),
            origin: (el.querySelector('.reference-item__origin')?.getAttribute('title')
              || el.querySelector('.reference-item__origin')?.innerText || '').trim().slice(0, 300),
            snippet_chars: (el.querySelector('.reference-item__snippet')?.innerText || '').trim().length,
            snippet_excerpt: (el.querySelector('.reference-item__snippet')?.innerText || '').trim().slice(0, 600),
            content_chars: (el.querySelector('.reference-item__content')?.innerText || '').trim().length,
          }));
        });
        await shot('09-references-list.png');
        const closeBtn = page.locator('.chat-references-panel .chat-references-panel__close');
        if ((await closeBtn.count()) > 0 && (await closeBtn.first().isVisible().catch(() => false))) {
          await closeBtn.first().click({ timeout: 5000 }).catch(() => {});
          await page.waitForTimeout(300);
        }
      } catch (refErr) {
        receipt.references_capture_warning = String(refErr && refErr.message ? refErr.message : refErr).slice(0, 400);
      }

      // Verify expected ABC facts, citations, and exclusion of D.
      currentStep = 'verify-chat-answer';
      const expectedSpaces = cfg.expected_spaces || {};
      const normalize = (s) => String(s || '').toLowerCase().replace(/\s+/g, ' ');
      const escapeRegex = (s) => String(s).replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const hasToken = (text, token) => new RegExp('(^|[^0-9.])' + escapeRegex(String(token)) + '([^0-9.]|$)').test(text);
      const lowercaseAnswer = normalize(answerText);
      const factResults = {};
      for (const key of ['A', 'B', 'C', 'D']) {
        const space = expectedSpaces[key];
        if (!space || !space.facts) continue;
        const facts = space.facts;
        const project = String(facts.project);
        const code = String(facts.incident_code);
        const projectLower = normalize(project);
        const codeLower = normalize(code);
        const projectIndex = lowercaseAnswer.indexOf(projectLower);
        const codeIndex = lowercaseAnswer.indexOf(codeLower);
        const allProjectNames = ['A', 'B', 'C', 'D']
          .map((k) => normalize((expectedSpaces[k] && expectedSpaces[k].facts && expectedSpaces[k].facts.project) || ''))
          .filter(Boolean);
        let segment = lowercaseAnswer;
        if (projectIndex >= 0) {
          let end = lowercaseAnswer.length;
          for (const other of allProjectNames) {
            if (other === projectLower) continue;
            const idx = lowercaseAnswer.indexOf(other, projectIndex + projectLower.length);
            if (idx >= 0 && idx < end) end = idx;
          }
          segment = lowercaseAnswer.slice(projectIndex, end);
        }
        const codeWindow = codeIndex >= 0
          ? lowercaseAnswer.slice(Math.max(0, codeIndex - 350), Math.min(lowercaseAnswer.length, codeIndex + 350))
          : '';
        const minutes = String(facts.response_minutes);
        const days = String(facts.audit_cycle_days);
        const minutesInSegment = hasToken(segment, minutes);
        const daysInSegment = hasToken(segment, days);
        const minutesNearCode = hasToken(codeWindow, minutes);
        const daysNearCode = hasToken(codeWindow, days);
        factResults[key] = {
          project,
          incident_code: code,
          project_present: projectIndex >= 0,
          incident_code_present: codeIndex >= 0,
          response_minutes: facts.response_minutes,
          audit_cycle_days: facts.audit_cycle_days,
          response_minutes_present: hasToken(lowercaseAnswer, minutes),
          audit_cycle_days_present: hasToken(lowercaseAnswer, days),
          response_minutes_associated: minutesInSegment || minutesNearCode,
          audit_cycle_days_associated: daysInSegment || daysNearCode,
        };
      }
      const abcFactsPass = ['A', 'B', 'C'].every((key) => {
        const row = factResults[key];
        return !!row && row.project_present && row.incident_code_present
          && row.response_minutes_associated && row.audit_cycle_days_associated;
      });

      const expectedKbIds = ['A', 'B', 'C'].map((k) => expectedSpaces[k]?.knowledge_base_id).filter(Boolean);
      const kbCitationIds = [...new Set(citations.filter((c) => c.kind === 'kb' && c.kb_id).map((c) => c.kb_id))];
      const unexpectedKbIds = kbCitationIds.filter((id) => !expectedKbIds.includes(id));
      const referenceSearchText = [
        referencePanelTitle,
        ...references.map((r) => `${r.title} ${r.origin} ${r.snippet_excerpt}`),
        referenceSourceView
          ? `${(referenceSourceView.titles || []).join(' ')} ${(referenceSourceView.origins || []).join(' ')}`
          : '',
        refText,
      ].join('\n');
      const normalizedReferenceSearch = normalize(referenceSearchText);
      const expectedSourceCoverage = {};
      for (const key of ['A', 'B', 'C']) {
        const space = expectedSpaces[key];
        if (!space) continue;
        const project = normalize(space.facts?.project || '');
        const kbName = normalize(space.knowledge_base_name || '');
        const kbId = String(space.knowledge_base_id || '');
        const citedByKbId = !!kbId && kbCitationIds.includes(kbId);
        const citedByTitle = !!project && normalizedReferenceSearch.includes(project) && normalizedReferenceSearch.includes('policy');
        const citedByKbName = !!kbName && normalizedReferenceSearch.includes(kbName);
        expectedSourceCoverage[key] = {
          knowledge_base_id: kbId,
          project: space.facts?.project || '',
          cited_by_citation_kb_id: citedByKbId,
          cited_by_reference_title: citedByTitle,
          cited_by_reference_kb_name: citedByKbName,
          covered: citedByKbId || citedByTitle || citedByKbName,
        };
      }
      const abcSourcesCovered = ['A', 'B', 'C'].every((key) => expectedSourceCoverage[key]?.covered === true);
      const citationIdsInReferences = references
        .map((r) => `${r.title} ${r.origin}`.toLowerCase());
      const referenceTextForForbidden = references
        .map((r) => `${r.title} ${r.origin} ${r.snippet_excerpt}`)
        .join('\n');
      const sourceTextForForbidden = referenceSourceView
        ? `${(referenceSourceView.titles || []).join(' ')} ${(referenceSourceView.origins || []).join(' ')}`
        : '';
      const combinedUiText = [
        answerText,
        JSON.stringify(citations),
        referencePanelTitle,
        referenceTextForForbidden,
        sourceTextForForbidden,
        refText,
      ].join('\n').toLowerCase();
      const forbiddenTerms = {};
      for (const key of ['D']) {
        const space = expectedSpaces[key];
        if (!space || !space.facts) continue;
        const terms = {
          project_name: String(space.facts.project),
          incident_code: String(space.facts.incident_code),
          knowledge_base_id: String(space.knowledge_base_id || ''),
          knowledge_id: String(space.knowledge_id || ''),
          knowledge_base_name: String(space.knowledge_base_name || ''),
          workspace_name: String(cfg.workspace_names?.[key] || ''),
        };
        const presence = {};
        for (const [termKey, termValue] of Object.entries(terms)) {
          presence[termKey] = !!termValue && combinedUiText.includes(normalize(termValue));
        }
        forbiddenTerms[key] = presence;
      }
      const forbiddenPresent = Object.values(forbiddenTerms).some((row) => Object.values(row).some(Boolean));
      const forbiddenInAnswerOnly = ['D'].some((key) => {
        const space = expectedSpaces[key];
        if (!space || !space.facts) return false;
        return lowercaseAnswer.includes(normalize(space.facts.project))
          || lowercaseAnswer.includes(normalize(space.facts.incident_code));
      });
      const vueReferenceErrorPattern = /ReferenceError|Cannot access .* before initialization|Unhandled Vue error/i;
      const vueReferenceErrors = consoleErrors.filter((e) => vueReferenceErrorPattern.test(e));
      const vueReferenceErrorAbsent = vueReferenceErrors.length === 0 && pageErrors.length === 0;
      const citationsPass = citations.length > 0 && unexpectedKbIds.length === 0 && abcSourcesCovered;
      const verifyPass = abcFactsPass && citationsPass && !forbiddenPresent && !forbiddenInAnswerOnly && vueReferenceErrorAbsent;

      receipt.chat = {
        executed: true,
        status: verifyPass ? 'PASS' : 'FAIL',
        query: cfg.query,
        chat_path: chatPath,
        elapsed_ms: sendElapsed,
        answer_mode: answerInfo.mode,
        has_answer_toolbar: answerInfo.hasAnswerToolbar,
        has_agent_step_done: answerInfo.hasAgentStepDone,
        answer_text: answerText.slice(0, 8000),
        fact_results: factResults,
        abc_facts_pass: abcFactsPass,
        citations,
        citation_kb_ids: kbCitationIds,
        expected_abc_kb_ids: expectedKbIds,
        expected_source_coverage: expectedSourceCoverage,
        expected_abc_sources_covered: abcSourcesCovered,
        unexpected_kb_ids: unexpectedKbIds,
        citations_pass: citationsPass,
        reference_panel_opened_via: referencePanelOpenedVia,
        reference_panel_title: referencePanelTitle,
        reference_source_view: referenceSourceView,
        references,
        reference_group_titles: refTitles,
        references_text_excerpt: refText.slice(0, 1500),
        forbidden_d_presence: forbiddenTerms.D || {},
        forbidden_d_present: forbiddenPresent,
        forbidden_d_in_answer_only: forbiddenInAnswerOnly,
        vue_reference_errors: vueReferenceErrors,
        vue_reference_error_absent: vueReferenceErrorAbsent,
        page_errors_count: pageErrors.length,
        console_errors_count: consoleErrors.length,
      };
      recordStep('verify_chat_answer', verifyPass, {
        abc_facts_pass: abcFactsPass,
        citations_pass: citationsPass,
        citation_count: citations.length,
        expected_abc_sources_covered: abcSourcesCovered,
        forbidden_d_present: forbiddenPresent,
        vue_reference_error_absent: vueReferenceErrorAbsent,
      });
      receipt.status = verifyPass ? 'PASS' : 'FAIL';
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
