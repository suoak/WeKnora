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
  const mode = cfg.mode || (cfg.existing_session_id ? 'existing_session' : (cfg.query ? 'chat' : 'selector_only'));
  const receipt = {
    schema_version: 'cross-workspace-live-browser.v2',
    status: 'FAIL',
    started_at: new Date().toISOString(),
    mode,
    source_sha: cfg.source_sha,
    frontend_source_sha: cfg.frontend_source_sha || null,
    selector_only: mode === 'selector_only',
    model_call_executed: false,
    existing_session_id: cfg.existing_session_id || null,
    expected_assistant_message_id: cfg.expected_assistant_message_id || null,
    rag_timeline_trigger_requested: cfg.rag_timeline_trigger === true,
    rag_timeline: null,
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
  const messageBoundResponses = [];
  const outboundBodies = [];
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
          const msgSourceMatch = url.pathname.match(/^\/api\/v1\/sessions\/([^/]+)\/messages\/([^/]+)\/knowledge\/([^/]+)(\/.*)?$/);
          if (msgSourceMatch) {
            const suffix = msgSourceMatch[4] || '';
            const action = suffix === '' ? 'metadata' : suffix.startsWith('/chunks/') ? 'chunk' : suffix === '/preview' ? 'preview' : suffix === '/download' ? 'download' : suffix;
            const record = {
              action,
              method: req.method(),
              path: url.pathname,
              status: resp.status(),
              session_id: msgSourceMatch[1],
              message_id: msgSourceMatch[2],
              knowledge_id: msgSourceMatch[3],
            };
            if (action === 'metadata' && !msgSourceMatch[4]) {
              try {
                const raw = await resp.text();
                const parsed = JSON.parse(raw);
                const data = parsed && parsed.data ? parsed.data : {};
                record.can_download_original = data.can_download_original === true;
                record.file_name = typeof data.file_name === 'string' ? data.file_name : '';
                record.file_type = typeof data.file_type === 'string' ? data.file_type : '';
                record.source = typeof data.source === 'string' ? data.source : '';
                record.type = typeof data.type === 'string' ? data.type : '';
                record.title = typeof data.title === 'string' ? data.title : '';
                record.knowledge_base_id = typeof data.knowledge_base_id === 'string' ? data.knowledge_base_id : '';
              } catch {}
            }
            if (action === 'chunk') {
              try {
                const raw = await resp.text();
                const parsed = JSON.parse(raw);
                const data = parsed && parsed.data ? parsed.data : {};
                record.chunk_id = typeof data.id === 'string' ? data.id : '';
                record.knowledge_id_in_body = typeof data.knowledge_id === 'string' ? data.knowledge_id : '';
                record.content_chars = typeof data.content === 'string' ? data.content.length : 0;
                record.content_excerpt = typeof data.content === 'string' ? data.content.slice(0, 500) : '';
                record.chunk_type = typeof data.chunk_type === 'string' ? data.chunk_type : '';
              } catch {}
            }
            if (action === 'preview' || action === 'download') {
              try {
                const buf = await resp.body();
                record.body_bytes = buf ? buf.length : 0;
                record.cache_control = await resp.headerValue('cache-control');
                record.content_type = await resp.headerValue('content-type');
                if (buf && buf.length > 0 && buf.length <= 200000) {
                  const text = buf.toString('utf8');
                  if (action === 'preview') record.text_excerpt = text.slice(0, 1200);
                  else record.error_excerpt = text.slice(0, 300);
                }
              } catch {}
            }
            messageBoundResponses.push(record);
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

    const expectedSpaces = cfg.expected_spaces || {};
    const targetAssistantMessageId = String(cfg.expected_assistant_message_id || '').trim();
    const ragTimelineTriggerRequested = cfg.rag_timeline_trigger === true;
    const messageRowSelector = (id) => `.message-row[data-message-id="${String(id)}"]`;
    const scopedRowSelector = ragTimelineTriggerRequested && targetAssistantMessageId
      ? messageRowSelector(targetAssistantMessageId)
      : '';
    const botScopeSelector = scopedRowSelector ? `${scopedRowSelector} .bot_msg` : '';
    const normalize = (value) => String(value || '').toLowerCase().replace(/\s+/g, ' ');
    const escapeRegex = (value) => String(value).replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const hasToken = (text, token) => new RegExp('(^|[^0-9.])' + escapeRegex(String(token)) + '([^0-9.]|$)').test(text);
    const panel = page.locator('.chat-references-panel');
    const cSpace = expectedSpaces.C || {};
    const cKbId = String(cSpace.knowledge_base_id || '');
    const cKnowledgeId = String(cSpace.knowledge_id || '');
    const cProject = String(cSpace.facts?.project || 'CYGNUS');
    const cIncidentCode = String(cSpace.facts?.incident_code || 'KH-C-28F66F1C5B6E262A');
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

    const readAnswerFromPage = async () => page.evaluate((scopeSelector) => {
      const bots = Array.from(document.querySelectorAll('.bot_msg'));
      const scoped = scopeSelector ? document.querySelector(scopeSelector) : null;
      const last = scoped || bots[bots.length - 1];
      if (!last) return { text: '', mode: 'none', hasAnswerToolbar: false, hasAgentStepDone: false };
      const agentAnswer = last.querySelector('.answer-content.markdown-content');
      const plainAnswer = last.querySelector('.ai-markdown-template.markdown-content');
      const el = agentAnswer || plainAnswer;
      return {
        text: el ? (el.innerText || '').trim() : '',
        mode: agentAnswer ? 'agent-stream' : plainAnswer ? 'plain-markdown' : 'none',
        hasAnswerToolbar: !!last.querySelector('.answer-toolbar'),
        hasAgentStepDone: !!last.querySelector('.agent-step-done'),
      };
    }, botScopeSelector);

    const waitForCompletedAnswer = async (timeoutMs = 240000) => {
      await page.waitForFunction((scopeSelector) => {
        const bots = Array.from(document.querySelectorAll('.bot_msg'));
        const scoped = scopeSelector ? document.querySelector(scopeSelector) : null;
        const last = scoped || bots[bots.length - 1];
        if (!last) return false;
        if (document.querySelector('.chat-global-wait')) return false;
        const answer = last.querySelector('.answer-content.markdown-content')
          || last.querySelector('.ai-markdown-template.markdown-content');
        if (!answer || !(answer.innerText || '').trim()) return false;
        return !!last.querySelector('.answer-toolbar') || !!last.querySelector('.agent-step-done');
      }, botScopeSelector, { timeout: timeoutMs });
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
      return answerInfo;
    };

    const collectCitations = async (scopeSelector = '') => page.evaluate((selector) => {
      const bots = Array.from(document.querySelectorAll('.bot_msg'));
      const last = selector ? document.querySelector(selector) : bots[bots.length - 1];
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
    }, scopeSelector);

    let observedSessionId = '';
    let chatPath = '';
    let sendElapsed = 0;
    let answerInfo = { text: '', mode: 'none', hasAnswerToolbar: false, hasAgentStepDone: false };
    let citations = [];
    let refTitles = [];
    let refText = '';
    let composerExactQueryFilled = false;
    let renderedUserQueryExact = false;

    // Fetch the authenticated catalog (same real API the scope popover uses)
    // so allowed citation KBs reflect actual authorization, including any
    // additional authorized workspace B KBs.
    const readAuthorizedCatalog = async () => {
      try {
        return await page.evaluate(async () => {
          const token = localStorage.getItem('weknora_token') || '';
          const tenantId = localStorage.getItem('weknora_selected_tenant_id') || '';
          const headers = {};
          if (token) headers.Authorization = `Bearer ${token}`;
          if (tenantId) headers['X-Tenant-ID'] = tenantId;
          const res = await fetch('/api/v1/sessions/knowledge-scope/catalog', { headers, credentials: 'include' });
          const status = res.status;
          let body = null;
          try { body = await res.json(); } catch {}
          const data = body && body.data ? body.data : body;
          const workspaces = Array.isArray(data?.workspaces) ? data.workspaces : [];
          return {
            status,
            workspaces: workspaces.map((ws) => ({
              tenant_id: ws.tenant_id,
              tenant_name: ws.tenant_name,
              knowledge_bases: Array.isArray(ws.knowledge_bases)
                ? ws.knowledge_bases.map((kb) => ({ id: kb.id, name: kb.name, type: kb.type }))
                : [],
            })),
          };
        });
      } catch (err) {
        return { status: null, error: String(err && err.message ? err.message : err).slice(0, 300), workspaces: [] };
      }
    };

    let authorizedCatalog = { status: null, workspaces: [] };

    if (mode === 'existing_session') {
      currentStep = 'open-existing-session';
      const existingSessionId = String(cfg.existing_session_id || '').trim();
      if (!existingSessionId) throw new Error('existing session id missing');
      const readRagTargetState = async () => page.evaluate((targetId) => {
        const row = document.querySelector(`.message-row[data-message-id="${targetId}"]`);
        const modeBtn = document.querySelector('.agent-mode-btn');
        if (!row) {
          return {
            row_present: false,
            rag_pipeline_progress: false,
            rag_answer_stack: false,
            agent_stream_display: false,
            tree_root_text: '',
            expand_controls: 0,
            expand_aria: null,
            mode_button_class: modeBtn ? modeBtn.className : '',
          };
        }
        const root = row.querySelector('.rag-pipeline-progress .action-card.tree-root');
        const expand = row.querySelector('.rag-pipeline-progress .tree-root-expand');
        return {
          row_present: true,
          rag_pipeline_progress: !!row.querySelector('.rag-pipeline-progress'),
          rag_answer_stack: !!row.querySelector('.rag-answer-stack'),
          agent_stream_display: !!row.querySelector('.agent-stream-display'),
          tree_root_text: root ? (root.innerText || '').trim().slice(0, 300) : '',
          expand_controls: row.querySelectorAll('.rag-pipeline-progress .tree-root-expand').length,
          expand_aria: expand ? expand.getAttribute('aria-expanded') : null,
          mode_button_class: modeBtn ? modeBtn.className : '',
        };
      }, targetAssistantMessageId);

      const openExistingViaRealUi = async () => {
        // Single-route load path; preserved for non-RAG existing-session checks.
        await page.goto(origin + '/platform/chat/' + encodeURIComponent(existingSessionId), { waitUntil: 'domcontentloaded', timeout: 45000 });
        await page.waitForLoadState('domcontentloaded');
        await page.waitForTimeout(800);
        await dismissNewcomerGuide();
      };

      if (ragTimelineTriggerRequested) {
        if (!targetAssistantMessageId) {
          throw new Error('rag timeline trigger mode requires expected_assistant_message_id');
        }
        // The historical quick-answer session state (last_request_state) is
        // hydrated by the real UI on route load; a hard refresh can race the
        // sidebar mode store into smart-reasoning. Navigate through the real
        // sidebar: open another session so the chat view remounts and the
        // target session route applies its persisted state before history loads.
        await openExistingViaRealUi();
        await dismissNewcomerGuide();
        await page.waitForTimeout(1200);
        currentStep = 'rag-timeline-open-via-sidebar';
        const sidebarAttempts = [];
        const attemptDeadline = Date.now() + 90000;
        let ragTargetReached = false;
        while (Date.now() < attemptDeadline && !ragTargetReached) {
          await dismissNewcomerGuide();
          const allToggle = page.locator('.recent-chats-all').first();
          if ((await allToggle.count()) > 0) {
            const expandedRows = await page.locator('.session-chat-row').count();
            if (expandedRows < 6) {
              await allToggle.click({ timeout: 5000 }).catch(() => {});
              await page.waitForTimeout(1200);
            }
          }
          const rowsInfo = await page.evaluate(() => Array.from(document.querySelectorAll('.session-chat-row'))
            .map((row) => ({
              text: (row.innerText || '').trim().slice(0, 120),
              active: row.classList.contains('session-chat-row--active'),
            })));
          const targetRow = page.locator('.session-chat-row', { hasText: 'Controlled all scope' }).first();
          const otherRow = page.locator('.session-chat-row').filter({ hasNotText: 'Controlled all scope' }).first();
          const targetRowCount = await targetRow.count();
          const otherRowCount = await otherRow.count();
          sidebarAttempts.push({
            at_ms: Date.now() - startedAt,
            row_count: rowsInfo.length,
            target_row_present: targetRowCount > 0,
            other_row_present: otherRowCount > 0,
            active_rows: rowsInfo.filter((row) => row.active).map((row) => row.text),
          });
          if (targetRowCount > 0 && otherRowCount > 0) {
            const currentPath = sanitizePath(page.url());
            if (currentPath !== `/platform/chat/${existingSessionId}`) {
              await otherRow.scrollIntoViewIfNeeded().catch(() => {});
              await otherRow.click({ timeout: 10000 }).catch(() => {});
              await page.waitForTimeout(3500);
              sidebarAttempts[sidebarAttempts.length - 1].clicked_other = true;
              await dismissNewcomerGuide();
            }
            await targetRow.scrollIntoViewIfNeeded().catch(() => {});
            await targetRow.click({ timeout: 10000 }).catch(() => {});
            sidebarAttempts[sidebarAttempts.length - 1].clicked_target = true;
            // Wait for target row history to mount and settle.
            await page.waitForFunction((targetId) => {
              const row = document.querySelector(`.message-row[data-message-id="${targetId}"]`);
              return !!row && !!row.querySelector('.rag-pipeline-progress, .agent-stream-display');
            }, targetAssistantMessageId, { timeout: 15000 }).catch(() => {});
            await page.waitForTimeout(1800);
            await dismissNewcomerGuide();
            await page.waitForTimeout(800);
            const state = await readRagTargetState();
            sidebarAttempts[sidebarAttempts.length - 1].target_state = state;
            if (state.rag_pipeline_progress) {
              ragTargetReached = true;
            }
          } else {
            await page.waitForTimeout(500);
          }
          if (!ragTargetReached) await page.waitForTimeout(700);
        }
        const finalRagState = await readRagTargetState();
        receipt.rag_timeline = {
          requested: true,
          requested_target_message_id: targetAssistantMessageId,
          reached: ragTargetReached,
          sidebar_attempts: sidebarAttempts,
          final_target_state: finalRagState,
        };        if (!ragTargetReached) {
          const notRunReason = 'historical session did not render an actual RagPipelineProgress timeline via real UI sidebar navigation';
          receipt.rag_timeline.status = 'NOT_RUN';
          receipt.rag_timeline.reason = notRunReason;
          await shot('rag-timeline-not-run.png').catch(() => {});
          receipt.chat = {
            executed: false,
            status: 'NOT_RUN',
            mode: 'existing_session_rag_timeline',
            model_call_executed: false,
            existing_session_id: existingSessionId,
            chat_path: sanitizePath(page.url()),
            reason: notRunReason,
            rag_timeline: receipt.rag_timeline,
          };
          throw new Error('__RAG_TIMELINE_NOT_RUN__:' + notRunReason);
        }
        receipt.rag_timeline.status = 'PASS';
        currentStep = 'open-existing-session';
        await waitForCompletedAnswer(120000);
        await dismissNewcomerGuide();
        chatPath = sanitizePath(page.url());
        observedSessionId = chatPath.split('/').filter(Boolean).pop() || existingSessionId;
        answerInfo = await readAnswerFromPage();
        citations = await collectCitations(botScopeSelector);
        refTitles = scopedRowSelector
          ? await page.locator(`${scopedRowSelector} .refer .doc-group-title`).allInnerTexts().catch(() => [])
          : await page.locator('.bot_msg .refer .doc-group-title').allInnerTexts().catch(() => []);
        refText = scopedRowSelector
          ? await page.locator(`${scopedRowSelector} .refer`).last().innerText().catch(() => '')
          : await page.locator('.bot_msg .refer').last().innerText().catch(() => '');
        authorizedCatalog = await readAuthorizedCatalog();
        await shot('07-chat-answer.png');
        recordStep('open_existing_session', answerInfo.text.length > 0 && citations.length > 0, {
          chat_path: chatPath,
          observed_session_id: observedSessionId,
          answer_chars: answerInfo.text.length,
          answer_mode: answerInfo.mode,
          citation_count: citations.length,
          references_group_count: refTitles.length,
          model_call_executed: false,
          rag_timeline_target_message_id: targetAssistantMessageId,
          rag_timeline_reached: true,
        });
      } else {
        await openExistingViaRealUi();
        await waitForCompletedAnswer(120000);
        await dismissNewcomerGuide();
        chatPath = sanitizePath(page.url());
        observedSessionId = chatPath.split('/').filter(Boolean).pop() || existingSessionId;
        answerInfo = await readAnswerFromPage();
        citations = await collectCitations();
        refTitles = await page.locator('.bot_msg .refer .doc-group-title').allInnerTexts().catch(() => []);
        refText = await page.locator('.bot_msg .refer').last().innerText().catch(() => '');
        authorizedCatalog = await readAuthorizedCatalog();
        await shot('07-chat-answer.png');
        recordStep('open_existing_session', answerInfo.text.length > 0 && citations.length > 0, {
          chat_path: chatPath,
          observed_session_id: observedSessionId,
          answer_chars: answerInfo.text.length,
          answer_mode: answerInfo.mode,
          citation_count: citations.length,
          references_group_count: refTitles.length,
          model_call_executed: false,
        });
      }
      receipt.chat = {
        executed: false,
        status: 'IN_PROGRESS',
        mode: 'existing_session',
        model_call_executed: false,
        existing_session_id: existingSessionId,
        chat_path: chatPath,
        answer_mode: answerInfo.mode,
        answer_text: answerInfo.text.slice(0, 8000),
        citations,
      };
    } else {
      currentStep = 'open-composer';
      await page.goto(origin + '/platform/creatChat', { waitUntil: 'domcontentloaded', timeout: 45000 });
      const trigger = page.locator('button.scope-selector-trigger');
      await trigger.waitFor({ state: 'visible', timeout: 30000 });
      await shot('02-composer.png');
      recordStep('open_composer', true, { path: sanitizePath(page.url()) });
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
      const checkList = popover.locator('.scope-check-list');
      await page.waitForFunction(() => {
        const pop = document.querySelector('.scope-popover');
        return !!pop && pop.querySelectorAll('.scope-check-list label.scope-check-item').length > 0;
      }, null, { timeout: 15000 });
      const wsName = (key) => expectedNames[key];
      const labelFor = (key) => {
        const name = wsName(key);
        return checkList.locator('label.scope-check-item').filter({
          has: page.locator(`.scope-check-item__name[title="${name}"]`),
        });
      };
      const beforeUncheck = await popover.locator('.scope-popover__count').first().innerText().catch(() => '');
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
        selected_count_indicator: beforeUncheck,
      });

      currentStep = 'select-workspaces';
      await labelFor('A').click();
      await labelFor('B').click();
      await labelFor('C').click();
      await page.waitForFunction(() => {
        const pop = document.querySelector('.scope-popover');
        if (!pop) return false;
        const items = Array.from(pop.querySelectorAll('.scope-check-list label.scope-check-item'));
        return items.length >= 3 && items.filter((el) => el.classList.contains('checked')).length >= 3;
      }, null, { timeout: 10000 });
      const selectedChecked = await checkList.locator('label.scope-check-item.checked .scope-check-item__name').allInnerTexts();
      const triggerLabel = (await trigger.innerText()).trim();
      await shot('05-scope-selected-abc.png');
      recordStep('select_abc_scope', selectedChecked.length === 3, {
        selected_workspace_names: selectedChecked,
        trigger_label: triggerLabel,
      });

      if (mode === 'selector_only') {
        await page.keyboard.press('Escape');
        receipt.status = 'PASS';
        receipt.chat = {
          executed: false,
          status: 'NOT_RUN',
          reason: 'selector-only invocation (no query supplied); no model call issued',
        };
      } else {
        currentStep = 'send-scoped-chat';
        await page.keyboard.press('Escape');
        await popover.waitFor({ state: 'hidden', timeout: 5000 }).catch(() => {});
        await dismissNewcomerGuide();
        await textarea.fill(cfg.query);
        const exactQueryValue = await textarea.inputValue();
        composerExactQueryFilled = exactQueryValue === cfg.query;
        recordStep('exact_query_filled', composerExactQueryFilled, {
          expected_chars: cfg.query.length,
          actual_chars: exactQueryValue.length,
          exact_match: composerExactQueryFilled,
        });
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
        const observedToasts = [];
        const sendDiag = {
          pre_click: sendPreState,
          exact_query_filled: composerExactQueryFilled,
          observed_toasts: observedToasts,
          post_click_samples: [],
          retry_via_enter: false,
        };
        receipt.model_call_executed = true;
        await sendBtn.click();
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
        chatPath = sanitizePath(page.url());
        observedSessionId = chatPath.split('/').filter(Boolean).pop() || '';
        answerInfo = await waitForCompletedAnswer(240000);
        citations = await collectCitations();
        refTitles = await page.locator('.bot_msg .refer .doc-group-title').allInnerTexts().catch(() => []);
        refText = await page.locator('.bot_msg .refer').last().innerText().catch(() => '');
        const lastUserText = (await page.locator('.msg-item-wrapper .user_msg').last().innerText().catch(() => '')).trim();
        renderedUserQueryExact = lastUserText === cfg.query.trim();
        authorizedCatalog = await readAuthorizedCatalog();
        await shot('07-chat-answer.png');
        sendElapsed = Date.now() - sendStart;
        recordStep('send_scoped_chat', answerInfo.text.length > 0, {
          chat_path: chatPath,
          observed_session_id: observedSessionId,
          elapsed_ms: sendElapsed,
          answer_chars: answerInfo.text.length,
          answer_mode: answerInfo.mode,
          has_answer_toolbar: answerInfo.hasAnswerToolbar,
          has_agent_step_done: answerInfo.hasAgentStepDone,
          citation_count: citations.length,
          references_group_count: refTitles.length,
          exact_query_filled: composerExactQueryFilled,
          rendered_user_query_exact: renderedUserQueryExact,
          rendered_user_query_chars: lastUserText.length,
        });
        receipt.chat = {
          executed: true,
          status: 'IN_PROGRESS',
          mode: 'chat',
          query: cfg.query,
          chat_path: chatPath,
          elapsed_ms: sendElapsed,
          answer_mode: answerInfo.mode,
          has_answer_toolbar: answerInfo.hasAnswerToolbar,
          has_agent_step_done: answerInfo.hasAgentStepDone,
          answer_text: answerInfo.text.slice(0, 8000),
          citations,
        };
      }
    }

    if (mode !== 'selector_only') {
      const answerText = answerInfo.text;
      currentStep = 'capture-references';
      const expectedNames = cfg.workspace_names || {};
      const assistantRowIds = await page.evaluate(() => Array.from(document.querySelectorAll('.message-row[data-message-id]'))
        .filter((el) => el.querySelector('.bot_msg'))
        .map((el) => el.getAttribute('data-message-id') || '')
        .filter(Boolean));
      const userRowIds = await page.evaluate(() => Array.from(document.querySelectorAll('.message-row[data-message-id]'))
        .filter((el) => !el.querySelector('.bot_msg'))
        .map((el) => el.getAttribute('data-message-id') || '')
        .filter(Boolean));

      const cCitation = citations.find((c) => c.kind === 'kb' && (
        (cKbId && c.kb_id === cKbId)
        || (cProject && normalize(c.doc).includes(normalize(cProject)))
      )) || null;
      let references = [];
      let referencePanelTitle = '';
      let referenceSourceView = null;
      let referencePanelOpenedVia = 'none';
      let referencesCaptureWarning = null;
      let clickedCitation = null;
      let sourceProbe = null;
      const targetRowScopeSelector = scopedRowSelector || null;
      let ragTimelineCapture = null;
      try {
        let targetLocator = null;
        if (ragTimelineTriggerRequested) {
          if (!targetRowScopeSelector) throw new Error('rag timeline trigger requires target message row');
          const targetRow = page.locator(targetRowScopeSelector).first();
          const expandBtn = targetRow.locator('.rag-pipeline-progress .tree-root-expand').first();
          if ((await expandBtn.count()) === 0) throw new Error('RagPipelineProgress expand control not found in target row');
          const beforeExpand = await targetRow.evaluate((row) => {
            const root = row.querySelector('.rag-pipeline-progress .action-card.tree-root');
            return {
              rag_pipeline_progress: !!row.querySelector('.rag-pipeline-progress'),
              rag_answer_stack: !!row.querySelector('.rag-answer-stack'),
              agent_stream_display: !!row.querySelector('.agent-stream-display'),
              is_rag_mode_class: !!row.querySelector('.agent-stream-display.is-rag-mode'),
              tree_root_text: root ? (root.innerText || '').trim().slice(0, 400) : '',
              expand_aria: row.querySelector('.rag-pipeline-progress .tree-root-expand')?.getAttribute('aria-expanded') || null,
              expand_controls: row.querySelectorAll('.rag-pipeline-progress .tree-root-expand').length,
            };
          });
          if (beforeExpand.expand_aria !== 'true') {
            await expandBtn.scrollIntoViewIfNeeded().catch(() => {});
            await expandBtn.click({ timeout: 10000 });
            await page.waitForTimeout(900);
          }
          await page.waitForFunction((selector) => {
            const row = document.querySelector(selector);
            return !!row && !!row.querySelector('.rag-pipeline-progress .tree-children-expanded');
          }, targetRowScopeSelector, { timeout: 10000 });
          const afterExpand = await targetRow.evaluate((row) => ({
            expand_aria: row.querySelector('.rag-pipeline-progress .tree-root-expand')?.getAttribute('aria-expanded') || null,
            expanded_container: !!row.querySelector('.rag-pipeline-progress .tree-children-expanded'),
            timeline_steps: Array.from(row.querySelectorAll('.rag-pipeline-progress .tree-children-expanded .action-card')).map((card) => ({
              class_name: card.className,
              role: card.getAttribute('role'),
              tabindex: card.getAttribute('tabindex'),
              has_reference_trigger_class: card.classList.contains('has-reference-trigger'),
              text_excerpt: (card.innerText || '').trim().slice(0, 400),
            })),
            progress_text_excerpt: (row.querySelector('.rag-pipeline-progress')?.innerText || '').trim().slice(0, 1600),
          }));
          const retrievalStep = targetRow.locator('.rag-pipeline-progress .tree-children-expanded .action-card.has-reference-trigger').first();
          const retrievalStepCount = await retrievalStep.count();
          if (retrievalStepCount === 0) throw new Error('RagPipelineProgress retrieval reference trigger not found after expanding timeline');
          await shot('07b-rag-timeline-expanded.png');
          const retrievalStepInfo = await retrievalStep.evaluate((card) => ({
            class_name: card.className,
            role: card.getAttribute('role'),
            tabindex: card.getAttribute('tabindex'),
            text_excerpt: (card.innerText || '').trim().slice(0, 500),
          }));
          await retrievalStep.scrollIntoViewIfNeeded().catch(() => {});
          await retrievalStep.click({ timeout: 10000 });
          referencePanelOpenedVia = 'rag-pipeline-retrieval-step-click';
          await page.waitForTimeout(600);
          ragTimelineCapture = {
            target_message_id: targetAssistantMessageId,
            before_expand: beforeExpand,
            after_expand: afterExpand,
            retrieval_step_count: retrievalStepCount,
            retrieval_step: retrievalStepInfo,
            opened_via: referencePanelOpenedVia,
          };
          receipt.rag_timeline = {
            ...(receipt.rag_timeline || {}),
            requested: true,
            requested_target_message_id: targetAssistantMessageId,
            reached: true,
            status: 'IN_PROGRESS',
            capture: ragTimelineCapture,
          };
        } else if (cCitation) {
          const indexInfo = await page.evaluate(({ kbId, project }) => {
            const norm = (v) => String(v || '').toLowerCase().replace(/\s+/g, ' ');
            const bots = Array.from(document.querySelectorAll('.bot_msg'));
            const last = bots[bots.length - 1];
            if (!last) return { index: -1, count: 0, clicked: null };
            const els = Array.from(last.querySelectorAll('.citation-kb'));
            let targetIdx = els.findIndex((el) => kbId && el.getAttribute('data-kb-id') === kbId);
            if (targetIdx < 0 && project) {
              targetIdx = els.findIndex((el) => norm(el.getAttribute('data-doc') || '').includes(norm(project)));
            }
            if (targetIdx < 0 && els.length) targetIdx = els.length - 1;
            const el = targetIdx >= 0 ? els[targetIdx] : null;
            if (el) el.scrollIntoView({ block: 'center' });
            return {
              index: targetIdx,
              count: els.length,
              clicked: el ? {
                kb_id: el.getAttribute('data-kb-id') || '',
                chunk_id: el.getAttribute('data-chunk-id') || '',
                doc: el.getAttribute('data-doc') || '',
              } : null,
            };
          }, { kbId: cKbId, project: cProject });
          if (indexInfo.clicked) {
            clickedCitation = indexInfo.clicked;
            targetLocator = page.locator('.bot_msg').last().locator('.citation-kb').nth(indexInfo.index);
            // DOM evaluation used an in-page normalize helper; if it threw above,
            // fall back to selector by attribute.
            await targetLocator.click({ timeout: 10000 });
            referencePanelOpenedVia = 'c-citation-kb-click';
          }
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

        // Observe the real source DOM across the transient source->list fallback.
        await page.evaluate(() => {
          const probe = {
            started_at: Date.now(),
            saw_source: false,
            saw_preview: false,
            saw_titles: [],
            saw_origins: [],
            saw_statuses: [],
            preview_texts: [],
            max_download_buttons: 0,
            saw_reference_list: false,
            observations: 0,
          };
          const pushUnique = (list, value) => {
            const v = String(value || '').trim();
            if (v && !list.includes(v) && list.length < 20) list.push(v);
          };
          const record = () => {
            probe.observations += 1;
            const p = document.querySelector('.chat-references-panel');
            if (!p) return;
            const src = p.querySelector('.reference-source');
            if (src) {
              probe.saw_source = true;
              for (const el of p.querySelectorAll('.reference-source__title')) pushUnique(probe.saw_titles, el.innerText);
              for (const el of p.querySelectorAll('.reference-source__origin')) pushUnique(probe.saw_origins, el.innerText);
              for (const el of p.querySelectorAll('.reference-source__status')) pushUnique(probe.saw_statuses, el.innerText);
              const btns = Array.from(src.querySelectorAll('button, a')).filter((el) => {
                const label = `${el.getAttribute('aria-label') || ''} ${el.getAttribute('title') || ''} ${(el.innerText || '').trim()}`.toLowerCase();
                return label.includes('download') || label.includes('下载');
              });
              probe.max_download_buttons = Math.max(probe.max_download_buttons, btns.length);
            }
            const prev = p.querySelector('.reference-source__preview');
            if (prev) {
              probe.saw_preview = true;
              pushUnique(probe.preview_texts, (prev.innerText || '').trim().slice(0, 6000));
            }
            if (p.querySelectorAll('.reference-item').length > 0) probe.saw_reference_list = true;
          };
          record();
          window.__sourceProbe = probe;
          window.__sourceProbeObserver = new MutationObserver(record);
          window.__sourceProbeObserver.observe(document.body, {
            subtree: true, childList: true, characterData: true, attributes: true,
          });
        });

        const probeDeadline = Date.now() + 20000;
        let lastDomSnapshot = null;
        let stopReason = 'timeout';
        if (ragTimelineTriggerRequested) {
          // The retrieval-step trigger opens the references list (not the
          // source view). Open C's source through the list item's real
          // "view source" button, matching the UI user flow.
          try {
            await page.waitForFunction(() => {
              const p = document.querySelector('.chat-references-panel');
              return !!p && p.querySelectorAll('.reference-item').length > 0;
            }, null, { timeout: 10000 });
            const cItem = page.locator('.chat-references-panel .reference-item', { hasText: cProject }).first();
            if ((await cItem.count()) > 0) {
              await shot('07d-references-list-from-rag-trigger.png').catch(() => {});
              const openBtn = cItem.locator('button.reference-item__open').first();
              if ((await openBtn.count()) > 0) {
                await openBtn.scrollIntoViewIfNeeded().catch(() => {});
                await openBtn.click({ timeout: 10000 });
                ragTimelineCapture.source_opened_via = 'references-list-c-source-button';
                receipt.rag_timeline.capture = ragTimelineCapture;
              }
            }
          } catch {}
        }
        while (Date.now() < probeDeadline) {
          const snap = await page.evaluate(() => {
            const p = document.querySelector('.chat-references-panel');
            if (!p) return { panel: false };
            const src = p.querySelector('.reference-source');
            const prev = p.querySelector('.reference-source__preview');
            return {
              panel: true,
              has_source: !!src,
              has_preview: !!prev,
              preview_text: prev ? (prev.innerText || '').trim().slice(0, 6000) : '',
              titles: Array.from(p.querySelectorAll('.reference-source__title')).map((el) => (el.innerText || '').trim()),
              source_text: src ? (src.innerText || '').trim().slice(0, 4000) : '',
              reference_items: p.querySelectorAll('.reference-item').length,
            };
          });
          lastDomSnapshot = snap;
          const metaReady = messageBoundResponses.some((r) => r.knowledge_id === cKnowledgeId && r.action === 'metadata');
          const chunkReady = messageBoundResponses.some((r) => r.knowledge_id === cKnowledgeId && r.action === 'chunk');
          const previewReady = messageBoundResponses.some((r) => r.knowledge_id === cKnowledgeId && r.action === 'preview');
          if (snap.has_preview && normalize(snap.preview_text).includes(normalize(cProject))) {
            stopReason = 'preview_rendered_project';
            break;
          }
          if ((snap.has_preview || snap.has_source) && previewReady && metaReady && chunkReady) {
            // Give the preview one extra render beat, then accept the snapshot.
            await page.waitForTimeout(400);
            stopReason = 'source_loaded';
            break;
          }
          if (!snap.has_source && snap.reference_items > 0 && metaReady && chunkReady) {
            stopReason = 'source_unavailable_fell_back_to_list';
            break;
          }
          await page.waitForTimeout(250);
        }
        // Allow async response body handlers to finish pushing records.
        await page.waitForTimeout(500);
        sourceProbe = await page.evaluate(() => {
          try { window.__sourceProbeObserver?.disconnect(); } catch {}
          const probe = window.__sourceProbe;
          return probe ? JSON.parse(JSON.stringify(probe)) : null;
        }).catch(() => null);
        await shot('08-reference-source-view.png');

        const probePreviewText = sourceProbe && Array.isArray(sourceProbe.preview_texts)
          ? sourceProbe.preview_texts.join('\n')
          : '';
        const domPreviewText = lastDomSnapshot && lastDomSnapshot.preview_text ? lastDomSnapshot.preview_text : '';
        const combinedPreviewText = [probePreviewText, domPreviewText].filter(Boolean).join('\n');
        const sawSource = Boolean((sourceProbe && sourceProbe.saw_source) || (lastDomSnapshot && lastDomSnapshot.has_source));
        const sawPreview = Boolean((sourceProbe && sourceProbe.saw_preview) || (lastDomSnapshot && lastDomSnapshot.has_preview));
        const visibleDownloadButtons = Math.max(
          Number(sourceProbe?.max_download_buttons || 0),
          (() => {
            return 0;
          })(),
        );
        referenceSourceView = {
          kind: sawPreview ? 'preview' : sawSource ? 'source-no-preview' : 'unavailable-or-list',
          saw_source_element: sawSource,
          saw_preview_element: sawPreview,
          titles: sourceProbe?.saw_titles || lastDomSnapshot?.titles || [],
          origins: sourceProbe?.saw_origins || [],
          statuses: sourceProbe?.saw_statuses || [],
          preview_mounted: sawPreview,
          preview_chars: combinedPreviewText.length,
          preview_text_excerpt: combinedPreviewText.slice(0, 1500),
          preview_contains_project: normalize(combinedPreviewText).includes(normalize(cProject)),
          preview_contains_incident_code: normalize(combinedPreviewText).includes(normalize(cIncidentCode)),
          preview_contains_operations_policy: normalize(combinedPreviewText).includes('operations policy'),
          download_button_visible_count: visibleDownloadButtons,
          source_text_excerpt: (lastDomSnapshot?.source_text || '').slice(0, 800),
          probe_stop_reason: stopReason,
          probe_observations: sourceProbe?.observations || 0,
          saw_reference_list: Boolean(sourceProbe?.saw_reference_list),
        };

        // Return to the references list if the source view is still open.
        const backBtn = page.locator('.chat-references-panel .chat-references-panel__back');
        if ((await backBtn.count()) > 0 && (await backBtn.first().isVisible().catch(() => false))) {
          await backBtn.first().click({ timeout: 10000 }).catch(() => {});
          await page.waitForTimeout(500);
        }
        await page.waitForFunction(() => {
          const p = document.querySelector('.chat-references-panel');
          if (!p) return false;
          return p.querySelectorAll('.reference-item').length > 0
            || !!p.querySelector('.chat-references-panel__empty')
            || !!p.querySelector('.reference-source__title');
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
        referencesCaptureWarning = String(refErr && refErr.message ? refErr.message : refErr).slice(0, 600);
        receipt.references_capture_warning = referencesCaptureWarning;
        // Best-effort close if drawer remained open.
        try {
          await page.evaluate(() => { try { window.__sourceProbeObserver?.disconnect(); } catch {} });
        } catch {}
        if (!referenceSourceView) {
          referenceSourceView = {
            kind: 'capture-exception',
            saw_source_element: false,
            saw_preview_element: false,
            preview_mounted: false,
            preview_contains_project: false,
            preview_contains_incident_code: false,
            preview_contains_operations_policy: false,
            download_button_visible_count: 0,
            error: referencesCaptureWarning,
          };
        }
      }

      // Verify expected ABC facts, citations, authorization, and exclusion of D.
      currentStep = 'verify-chat-answer';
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

      // Allowed citation KBs are the original A/B/C KBs plus any KB actually
      // visible in the authenticated catalog for selected authorized workspaces
      // (e.g. an additional authorized B KB). D remains excluded.
      const authorizedKbsByWorkspace = {};
      const allowedCatalogKbIds = [];
      for (const ws of authorizedCatalog.workspaces || []) {
        const wsName = String(ws.tenant_name || '');
        for (const key of ['A', 'B', 'C']) {
          if (wsName === expectedNames[key]) {
            authorizedKbsByWorkspace[key] = (ws.knowledge_bases || []).map((kb) => ({ id: kb.id, name: kb.name }));
            for (const kb of ws.knowledge_bases || []) {
              if (kb.id) allowedCatalogKbIds.push(kb.id);
            }
          }
        }
      }
      const expectedKbIds = ['A', 'B', 'C'].map((k) => expectedSpaces[k]?.knowledge_base_id).filter(Boolean);
      const allowedCitationKbIds = [...new Set([...expectedKbIds, ...allowedCatalogKbIds])];
      const kbCitationIds = [...new Set(citations.filter((c) => c.kind === 'kb' && c.kb_id).map((c) => c.kb_id))];
      const unexpectedKbIds = kbCitationIds.filter((id) => !allowedCitationKbIds.includes(id));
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

      // Wait briefly for any pending response listeners to record routes.
      await page.waitForTimeout(300);
      const expectedSessionId = mode === 'existing_session'
        ? String(cfg.existing_session_id || observedSessionId)
        : observedSessionId;
      const cMetaResponses = messageBoundResponses.filter((r) => r.knowledge_id === cKnowledgeId && r.action === 'metadata');
      const cChunkResponses = messageBoundResponses.filter((r) => r.knowledge_id === cKnowledgeId && r.action === 'chunk');
      const cPreviewResponses = messageBoundResponses.filter((r) => r.knowledge_id === cKnowledgeId && r.action === 'preview');
      const expectedMessageId = String(
        cfg.expected_assistant_message_id
        || (cMetaResponses[0] && cMetaResponses[0].message_id)
        || assistantRowIds[assistantRowIds.length - 1]
        || '',
      );
      const isCourceRoute = (r) => r && r.knowledge_id === cKnowledgeId
        && r.session_id === expectedSessionId
        && r.message_id === expectedMessageId;
      const cMetaExact = cMetaResponses.filter(isCourceRoute);
      const cChunkExact = cChunkResponses.filter(isCourceRoute);
      const cPreviewExact = cPreviewResponses.filter(isCourceRoute);
      const metadataRecord = cMetaExact.find((r) => r.status === 200) || cMetaResponses.find((r) => r.status === 200) || cMetaResponses[0] || null;
      const chunkRecord = cChunkExact.find((r) => r.status === 200) || cChunkResponses.find((r) => r.status === 200) || cChunkResponses[0] || null;
      const previewRecord = cPreviewExact.find((r) => r.status === 200) || cPreviewResponses.find((r) => r.status === 200) || cPreviewResponses[0] || null;
      const metadata200 = Boolean(metadataRecord && metadataRecord.status === 200
        && metadataRecord.session_id === expectedSessionId
        && metadataRecord.message_id === expectedMessageId);
      const chunk200 = Boolean(chunkRecord && chunkRecord.status === 200
        && chunkRecord.session_id === expectedSessionId
        && chunkRecord.message_id === expectedMessageId
        && Number(chunkRecord.content_chars || 0) > 0);
      const preview200 = Boolean(previewRecord && previewRecord.status === 200
        && previewRecord.session_id === expectedSessionId
        && previewRecord.message_id === expectedMessageId
        && Number(previewRecord.body_bytes || 0) > 0);
      if (mode !== 'existing_session' && !expectedMessageId) {
        // New chat always has a completed persisted assistant message id by now.
      }
      const cKnowledgeIdLower = String(cKnowledgeId).toLowerCase();
      const legacyKnowledgeRequests = network.filter((r) => {
        const lower = r.path.toLowerCase();
        return lower === `/api/v1/knowledge/${cKnowledgeIdLower}`
          || lower.startsWith(`/api/v1/knowledge/${cKnowledgeIdLower}/`);
      });
      const legacyChunkByRequests = network.filter((r) => r.path.toLowerCase().startsWith('/api/v1/chunks/by-id/'));
      const scopedSuggestionRequests = network.filter((r) => {
        if (observedSessionId && !r.path.includes(`/sessions/${observedSessionId}/`)) return false;
        return /\/messages\/[^/]+\/suggestions$/.test(r.path) || /\/suggestion-events$/.test(r.path);
      });
      const suggestionPostRequests = scopedSuggestionRequests.filter((r) => r.method === 'POST' && /\/suggestions$/.test(r.path));
      const suggestionPost500 = scopedSuggestionRequests.filter((r) => r.method === 'POST' && r.status >= 500);
      const suggestionPostSuccess = suggestionPostRequests.filter((r) => r.status < 300);
      const scopedSuggestionAbsent = scopedSuggestionRequests.length === 0 && suggestionPost500.length === 0;
      const autoSuggestionsVisible = await page.evaluate(() => {
        const bots = Array.from(document.querySelectorAll('.bot_msg'));
        const last = bots[bots.length - 1];
        if (!last) return { count: 0, visible: false, text: '' };
        const els = Array.from(last.querySelectorAll('.follow-ups'));
        const visible = els.some((el) => !!(el.offsetWidth || el.offsetHeight || el.getClientRects().length));
        return { count: els.length, visible, text: els.map((el) => (el.innerText || '').trim()).join(' ').slice(0, 300) };
      });
      const automaticSuggestionsAbsent = autoSuggestionsVisible.count === 0 && !autoSuggestionsVisible.visible;
      const legacyRouteAbsent = legacyKnowledgeRequests.length === 0 && legacyChunkByRequests.length === 0;

      const previewContentOk = Boolean(referenceSourceView
        && referenceSourceView.saw_preview_element === true
        && referenceSourceView.preview_mounted === true
        && referenceSourceView.preview_contains_project === true
        && referenceSourceView.preview_contains_incident_code === true
        && referenceSourceView.preview_contains_operations_policy === true
        && Number(referenceSourceView.preview_chars || 0) > 0);
      const previewRouteContentOk = Boolean(previewRecord
        && previewRecord.status === 200
        && normalize(previewRecord.text_excerpt || '').includes(normalize(cProject))
        && normalize(previewRecord.text_excerpt || '').includes(normalize(cIncidentCode)));
      const downloadHidden = Number(referenceSourceView?.download_button_visible_count || 0) === 0;

      // Direct real-session message-bound download denial check using the real
      // browser login token from localStorage (never printed or stored).
      let directDownloadStatus = null;
      let directDownloadError = null;
      if (expectedSessionId && expectedMessageId && cKnowledgeId) {
        try {
          const downloadPath = `/api/v1/sessions/${encodeURIComponent(expectedSessionId)}/messages/${encodeURIComponent(expectedMessageId)}/knowledge/${encodeURIComponent(cKnowledgeId)}/download`;
          directDownloadStatus = await page.evaluate(async (targetPath) => {
            const token = localStorage.getItem('weknora_token') || '';
            const tenantId = localStorage.getItem('weknora_selected_tenant_id') || '';
            const headers = {};
            if (token) headers.Authorization = `Bearer ${token}`;
            if (tenantId) headers['X-Tenant-ID'] = tenantId;
            const res = await fetch(targetPath, { method: 'GET', headers, credentials: 'include' });
            return res.status;
          }, downloadPath);
        } catch (err) {
          directDownloadError = String(err && err.message ? err.message : err).slice(0, 300);
        }
      }
      const downloadDenied = Boolean(metadataRecord && metadataRecord.can_download_original === false)
        && (directDownloadStatus === 403 || directDownloadStatus === 401);

      const vueReferenceErrorPattern = /ReferenceError|Cannot access .* before initialization|Unhandled Vue error|TypeError/i;
      const vueReferenceErrors = consoleErrors.filter((e) => vueReferenceErrorPattern.test(e));
      const vueReferenceErrorAbsent = vueReferenceErrors.length === 0 && pageErrors.length === 0;
      const citationsPass = citations.length > 0 && unexpectedKbIds.length === 0 && abcSourcesCovered;
      const sourceRoutesPass = metadata200 && chunk200 && preview200 && legacyRouteAbsent;
      const verifyPass = abcFactsPass && citationsPass && !forbiddenPresent && !forbiddenInAnswerOnly
        && vueReferenceErrorAbsent && sourceRoutesPass && previewContentOk && previewRouteContentOk
        && downloadHidden && downloadDenied && scopedSuggestionAbsent && automaticSuggestionsAbsent
        && (mode !== 'chat' || (composerExactQueryFilled && renderedUserQueryExact))
        && (!ragTimelineTriggerRequested || (referencePanelOpenedVia === 'rag-pipeline-retrieval-step-click'
          && !!receipt.rag_timeline && receipt.rag_timeline.reached === true));
      if (ragTimelineTriggerRequested && receipt.rag_timeline) {
        receipt.rag_timeline.status = verifyPass ? 'PASS' : 'FAIL';
      }

      const messageSourceCheck = {
        expected_session_id: expectedSessionId,
        expected_assistant_message_id: expectedMessageId,
        assistant_row_ids: assistantRowIds,
        user_row_ids: userRowIds,
        expected_c_knowledge_id: cKnowledgeId,
        expected_c_knowledge_base_id: cKbId,
        expected_metadata_path: `/api/v1/sessions/${expectedSessionId}/messages/${expectedMessageId}/knowledge/${cKnowledgeId}`,
        targeted_c_citation: cCitation,
        clicked_citation: clickedCitation,
        c_metadata_response: metadataRecord,
        c_chunk_response: chunkRecord,
        c_preview_response: previewRecord ? { ...previewRecord, text_excerpt: (previewRecord.text_excerpt || '').slice(0, 800) } : null,
        metadata_message_bound_200: metadata200,
        chunk_message_bound_200: chunk200,
        preview_message_bound_200: preview200,
        preview_route_content_ok: previewRouteContentOk,
        metadata_can_download_original: metadataRecord ? metadataRecord.can_download_original : null,
        legacy_knowledge_c_requests: legacyKnowledgeRequests,
        legacy_chunk_by_id_requests: legacyChunkByRequests,
        legacy_routes_absent: legacyRouteAbsent,
        scoped_suggestion_requests: scopedSuggestionRequests,
        suggestion_post_requests: suggestionPostRequests,
        suggestion_post_500_count: suggestionPost500.length,
        suggestion_post_success_count: suggestionPostSuccess.length,
        scoped_suggestion_absent: scopedSuggestionAbsent,
        automatic_suggestions_visible: autoSuggestionsVisible,
        automatic_suggestions_absent: automaticSuggestionsAbsent,
        preview_content_ok: previewContentOk,
        download_button_hidden: downloadHidden,
        direct_download_http_status: directDownloadStatus,
        direct_download_error: directDownloadError,
        download_denied_for_viewer: downloadDenied,
        message_bound_requests: messageBoundResponses.filter((r) => r.path.includes(cKnowledgeId)).slice(0, 25),
      };

      receipt.chat = {
        ...(receipt.chat || {}),
        executed: mode === 'chat',
        status: verifyPass ? 'PASS' : 'FAIL',
        mode,
        model_call_executed: receipt.model_call_executed,
        query: cfg.query || (receipt.chat && receipt.chat.query) || null,
        existing_session_id: cfg.existing_session_id || null,
        chat_path: chatPath,
        elapsed_ms: sendElapsed || (receipt.chat && receipt.chat.elapsed_ms) || 0,
        answer_mode: answerInfo.mode,
        has_answer_toolbar: answerInfo.hasAnswerToolbar,
        has_agent_step_done: answerInfo.hasAgentStepDone,
        answer_text: answerText.slice(0, 8000),
        fact_results: factResults,
        abc_facts_pass: abcFactsPass,
        citations,
        citation_kb_ids: kbCitationIds,
        expected_abc_kb_ids: expectedKbIds,
        authorized_catalog_kbs_by_workspace: authorizedKbsByWorkspace,
        authorized_catalog_kb_ids: allowedCatalogKbIds,
        allowed_citation_kb_ids: allowedCitationKbIds,
        expected_source_coverage: expectedSourceCoverage,
        expected_abc_sources_covered: abcSourcesCovered,
        unexpected_kb_ids: unexpectedKbIds,
        citations_pass: citationsPass,
        reference_panel_opened_via: referencePanelOpenedVia,
        rag_timeline_trigger_requested: ragTimelineTriggerRequested,
        rag_timeline: receipt.rag_timeline,
        rag_timeline_capture: ragTimelineCapture,
        reference_panel_title: referencePanelTitle,
        reference_source_view: referenceSourceView,
        references,
        reference_group_titles: refTitles,
        references_text_excerpt: refText.slice(0, 1500),
        forbidden_d_presence: forbiddenTerms.D || {},
        forbidden_d_present: forbiddenPresent,
        forbidden_d_in_answer_only: forbiddenInAnswerOnly,
        exact_query_filled: composerExactQueryFilled,
        rendered_user_query_exact: renderedUserQueryExact,
        vue_reference_errors: vueReferenceErrors,
        vue_reference_error_absent: vueReferenceErrorAbsent,
        page_errors_count: pageErrors.length,
        console_errors_count: consoleErrors.length,
        message_source_check: messageSourceCheck,
      };
      receipt.authorized_catalog = {
        status: authorizedCatalog.status,
        workspaces: authorizedCatalog.workspaces,
        allowed_citation_kb_ids: allowedCitationKbIds,
      };
      receipt.message_bound_responses = messageBoundResponses.slice(0, 50);
      receipt.suggestion_requests = scopedSuggestionRequests.slice(0, 30);
      receipt.legacy_source_requests = [...legacyKnowledgeRequests, ...legacyChunkByRequests].slice(0, 30);
      receipt.status = verifyPass ? 'PASS' : 'FAIL';
      recordStep('verify_source_access', sourceRoutesPass && previewContentOk && previewRouteContentOk
        && legacyRouteAbsent && downloadHidden && downloadDenied && scopedSuggestionAbsent
        && automaticSuggestionsAbsent && vueReferenceErrorAbsent, {
        source_routes_pass: sourceRoutesPass,
        metadata_message_bound_200: metadata200,
        chunk_message_bound_200: chunk200,
        preview_message_bound_200: preview200,
        preview_content_ok: previewContentOk,
        preview_route_content_ok: previewRouteContentOk,
        legacy_routes_absent: legacyRouteAbsent,
        download_hidden: downloadHidden,
        download_denied_for_viewer: downloadDenied,
        scoped_suggestion_absent: scopedSuggestionAbsent,
        automatic_suggestions_absent: automaticSuggestionsAbsent,
        vue_reference_error_absent: vueReferenceErrorAbsent,
        reference_source_kind: referenceSourceView?.kind || null,
        probe_stop_reason: referenceSourceView?.probe_stop_reason || null,
      });
      recordStep('verify_chat_answer', verifyPass, {
        abc_facts_pass: abcFactsPass,
        citations_pass: citationsPass,
        citation_count: citations.length,
        expected_abc_sources_covered: abcSourcesCovered,
        forbidden_d_present: forbiddenPresent,
        vue_reference_error_absent: vueReferenceErrorAbsent,
        message_source_pass: sourceRoutesPass && previewContentOk && previewRouteContentOk
          && downloadHidden && downloadDenied && scopedSuggestionAbsent && automaticSuggestionsAbsent,
        exact_query_filled: composerExactQueryFilled,
        rendered_user_query_exact: renderedUserQueryExact,
      });
    }

  } catch (err) {
    const rawMessage = String(err && err.message ? err.message : err).slice(0, 600);
    if (rawMessage.startsWith('__RAG_TIMELINE_NOT_RUN__:')) {
      receipt.status = 'NOT_RUN';
      receipt.rag_timeline_not_run = {
        step: currentStep,
        reason: rawMessage.slice('__RAG_TIMELINE_NOT_RUN__:'.length),
      };
    } else {
      receipt.status = 'FAIL';
      receipt.failure = {
        step: currentStep,
        message: rawMessage,
      };
      if (page) {
        try {
          await shot(`failure-${currentStep}.png`);
        } catch {}
      }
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
  process.exit(receipt.status === 'PASS' || receipt.status === 'NOT_RUN' ? 0 : 1);
}

main().catch((err) => {
  process.stdout.write(JSON.stringify({ status: 'FAIL', failure: String(err && err.message ? err.message : err).slice(0, 500) }) + '\n');
  process.exit(1);
});
