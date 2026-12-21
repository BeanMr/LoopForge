const fs = require('node:fs');
const vm = require('node:vm');
const assert = require('node:assert/strict');

const bundle = fs.readFileSync(process.argv[2], 'utf8');

function source(name) {
  const match = new RegExp('^(?:async )?function ' + name + '\\(', 'm').exec(bundle);
  assert(match, `missing function ${name}`);
  const tail = bundle.slice(match.index);
  const next = /\n(?:async )?function |\n(?:let|const) [A-Za-z]|\n\/\/ /.exec(tail);
  return next ? tail.slice(0, next.index) : tail;
}

const context = {
  state: {
    data: {
      agents: [
        {
          id: 'agent-with-expand',
          artifactOutputs: [
            { name: 'agent-brief', path: 'agent-brief.html', mediaType: 'text/html', required: true, inlineExpand: true },
          ],
        },
      ],
    },
    approvalItems: [],
  },
  escapeHTML(s) {
    return String(s ?? '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  },
  lfT(zh) {
    return zh;
  },
  huiIcon(name) {
    return `<i data-icon="${name}"></i>`;
  },
  isHTMLArtifact(a) {
    const type = String(a?.mediaType || '').split(';')[0].trim().toLowerCase();
    const path = String(a?.path || '').toLowerCase();
    return type === 'text/html' || path.endsWith('.html') || path.endsWith('.htm');
  },
  isRunRetrospectiveArtifact() {
    return false;
  },
  artifactDeliveryName(a) {
    return a?.name || a?.path || '';
  },
};

vm.createContext(context);
for (const fn of [
  'approvalArtifactContractFor',
  'approvalHTMLAutoExpand',
  'approvalArtifactLinksHTML',
  'bindReviewArtifactActions',
  'isHTMLArtifactContract',
]) {
  vm.runInContext(source(fn), context);
}

// 1. Auto-expanded HTML artifact renders open with decision pill & takes priority over regular HTML prototypes.
const run = {
  id: 'run-42',
  workflowSnapshot: {
    nodes: [
      {
        id: 'draft',
        artifactOutputs: [
          { name: 'proto-1', path: 'proto-1.html', mediaType: 'text/html', required: false },
          { name: 'proto-2', path: 'proto-2.html', mediaType: 'text/html', required: false },
          { name: 'proto-3', path: 'proto-3.html', mediaType: 'text/html', required: false },
        ],
      },
      {
        id: 'present-decision',
        agentId: 'agent-with-expand',
        artifactOutputs: [
          { name: '架构与用户旅程流程图', path: 'decision-flow.html', mediaType: 'text/html', required: true, inlineExpand: true },
        ],
      },
    ],
    edges: [{ source: 'draft', target: 'present-decision' }],
  },
  nodes: {
    draft: { status: 'succeeded', attempt: 1 },
    'present-decision': { status: 'waiting_approval', attempt: 1 },
  },
  artifacts: [
    { id: 'a1', nodeId: 'draft', attempt: 1, name: 'proto-1', path: 'proto-1.html', mediaType: 'text/html' },
    { id: 'a2', nodeId: 'draft', attempt: 1, name: 'proto-2', path: 'proto-2.html', mediaType: 'text/html' },
    { id: 'a3', nodeId: 'draft', attempt: 1, name: 'proto-3', path: 'proto-3.html', mediaType: 'text/html' },
    { id: 'a4', nodeId: 'present-decision', attempt: 1, name: '架构与用户旅程流程图', path: 'decision-flow.html', mediaType: 'text/html' },
  ],
};

const html = context.approvalArtifactLinksHTML(run, { id: 'present-decision' });
assert.match(html, /class="approval-proto-details is-inline-expanded" open /);
assert.match(html, /决策视图<\/span>\s*<span>架构与用户旅程流程图<\/span>\s*<span class="approval-proto-hint" data-i18n-data>收起预览<\/span>/);
// Regular HTML prototype remains collapsed by default.
assert.match(html, /<details class="approval-proto-details" data-approval-proto-url="\/api\/runs\/run-42\/artifacts\/a1"/);
assert.match(html, /HTML 原型<\/span>\s*<span>proto-1<\/span>\s*<span class="approval-proto-hint" data-i18n-data>展开交互预览<\/span>/);
// Priority sorting keeps decision-flow.html within the top-3 cap even when 3 upstream prototypes came first.
assert.equal((html.match(/<details class="approval-proto-details/g) || []).length, 3);
assert.doesNotMatch(html, /artifacts\/a3" data-approval-proto-title/);

// Agent-level artifact contract fallback also enables auto-expand.
assert.equal(
  context.approvalHTMLAutoExpand(run, { nodeId: 'present-decision', name: 'agent-brief', path: 'agent-brief.html', mediaType: 'text/html' }),
  true,
);

// 2. bindReviewArtifactActions mounts the sandboxed iframe immediately when details.open is true on initial render.
function makeDetails(open, url, title) {
  const hint = { textContent: open ? '收起预览' : '展开交互预览' };
  const children = [];
  const body = {
    children,
    querySelector(sel) {
      return sel === 'iframe' ? children.find(c => c.tagName === 'IFRAME') || null : null;
    },
    appendChild(el) {
      children.push(el);
    },
  };
  const listeners = {};
  return {
    open,
    dataset: { approvalProtoUrl: url, approvalProtoTitle: title },
    hint,
    body,
    querySelector(sel) {
      if (sel === '.approval-proto-hint') return hint;
      if (sel === '.approval-proto-body') return body;
      return null;
    },
    addEventListener(evt, fn) {
      listeners[evt] = fn;
    },
    dispatchToggle(nextOpen) {
      this.open = nextOpen;
      if (listeners.toggle) listeners.toggle();
    },
  };
}

const openDetails = makeDetails(true, '/api/runs/run-42/artifacts/a4', '架构与用户旅程流程图');
const closedDetails = makeDetails(false, '/api/runs/run-42/artifacts/a1', 'proto-1');
context.document = {
  createElement(tag) {
    const attrs = {};
    return {
      tagName: tag.toUpperCase(),
      attrs,
      setAttribute(k, v) {
        attrs[k] = v;
      },
    };
  },
};
const root = {
  querySelectorAll(sel) {
    if (sel === '.approval-proto-details') return [openDetails, closedDetails];
    return [];
  },
};

context.bindReviewArtifactActions(root, run);
assert.equal(openDetails.body.children.length, 1, 'open details must mount iframe immediately');
assert.equal(openDetails.body.children[0].src, '/api/runs/run-42/artifacts/a4');
assert.equal(openDetails.body.children[0].attrs.sandbox, 'allow-scripts allow-forms');
assert.equal(openDetails.body.children[0].attrs.referrerpolicy, 'no-referrer');
assert.equal(openDetails.hint.textContent, '收起预览');

// Collapsed details does not eagerly load iframe until toggled open.
assert.equal(closedDetails.body.children.length, 0);
closedDetails.dispatchToggle(true);
assert.equal(closedDetails.body.children.length, 1);
assert.equal(closedDetails.hint.textContent, '收起预览');
openDetails.dispatchToggle(false);
assert.equal(openDetails.hint.textContent, '展开交互预览');

// 3. Flow editor HTML contract detector.
assert.equal(context.isHTMLArtifactContract({ mediaType: 'text/html', path: 'out.txt' }), true);
assert.equal(context.isHTMLArtifactContract({ mediaType: 'text/markdown', path: 'decision-flow.html' }), true);
assert.equal(context.isHTMLArtifactContract({ mediaType: 'text/markdown', path: 'plan.md' }), false);
