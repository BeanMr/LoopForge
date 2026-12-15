import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, settle } from '../lib/load-app.mjs';

test('refreshRunSOPButtonHTML hides button after a routing decision exists', async (t) => {
  const app = await loadApp();
  t.after(app.close);

  const res = app.evaluate(`
    (() => {
      state.data.workflows = [{ id: 'wf-route', name: 'Delivery', version: 11, revision: 36, nodes: [] }];
      const baseRun = {
        id: 'run-route-1',
        status: 'waiting',
        workflowId: 'wf-route',
        workflowSnapshot: { id: 'wf-route', name: 'Delivery', version: 8, revision: 31, nodes: [{ id: 'schema-gate', type: 'script' }, { id: 'reconcile', type: 'agent' }] },
        nodes: {
          'schema-gate': { status: 'succeeded' },
          reconcile: { status: 'waiting_approval' },
        },
      };
      const beforeRoute = refreshRunSOPButtonHTML(baseRun);
      const afterRoute = refreshRunSOPButtonHTML({
        ...baseRun,
        nodes: {
          ...baseRun.nodes,
          'schema-gate': { status: 'succeeded', routeDecision: { selectedEdges: { 'id:e1': true } } },
        },
      });
      const pendingRoute = refreshRunSOPButtonHTML({
        ...baseRun,
        nodes: {
          ...baseRun.nodes,
          reconcile: { status: 'waiting_approval', gateResult: { decision: 'human', route: ['next'] } },
        },
      });
      return { beforeRoute, afterRoute, pendingRoute };
    })()
  `);

  assert.match(res.beforeRoute, /data-refresh-run-sop="run-route-1"/);
  assert.equal(res.afterRoute, '');
  assert.equal(res.pendingRoute, '');
});

test('approval card renders dynamic repository freeze panel, adds repo, and sends repositories on approve', async (t) => {
  const app = await loadApp({
    routes: [
      {
        method: 'GET',
        path: '/api/runs/run-dyn-ui/repository-scope',
        body: {
          runId: 'run-dyn-ui',
          dynamic: true,
          bindingState: 'provisional',
          workBranch: 'feature/requirement-48-20261215-1900',
          trustedHost: 'git.example.com',
          trustedOrg: 'acme/team',
          repositories: [
            { repositoryId: 'repo-arch', name: 'arch-hub', cloneUrl: 'https://git.example.com/acme/team/arch-hub.git', baseBranch: 'feature-130', readOnly: true },
          ],
          proposed: [
            { project: 'acme/team/chat-svc', baseBranch: 'feature-130', readOnly: false, reason: 'Retire legacy live code' },
          ],
          availableRepositories: [
            { id: 'repo-arch', name: 'arch-hub', cloneUrl: 'https://git.example.com/acme/team/arch-hub.git', defaultBranch: 'feature-130' },
          ],
        },
      },
      { method: 'POST', path: '/api/runs/run-dyn-ui/approve', body: { status: 'ok' } },
      { method: 'GET', path: '/api/runs', body: [] },
      { method: 'GET', path: '/api/tasks', body: [] },
      { method: 'GET', path: '/api/issues', body: [] },
    ],
  });
  t.after(app.close);

  app.evaluate(`
    (() => {
      const run = {
        id: 'run-dyn-ui',
        status: 'waiting',
        workflowId: 'wf-dyn',
        executionContext: { repositoryBindingState: 'provisional', dynamicWorkBranch: 'feature/requirement-48-20261215-1900' },
        workflowSnapshot: {
          id: 'wf-dyn',
          name: 'Dynamic Delivery',
          dynamicRepositories: true,
          nodes: [{ id: 'approve-plan', name: 'Plan Approval', type: 'approval', freezeRepositories: true }],
          edges: [],
        },
        nodes: { 'approve-plan': { status: 'waiting_approval', attempt: 1 } },
      };
      state.data.runs = [run];
      state.activeRun = run;
      const box = document.createElement('div');
      box.id = 'testDynamicFreezeBox';
      box.innerHTML = humanDecisionPanelHTML(run.id, 'approve-plan', run.nodes['approve-plan'], run.workflowSnapshot.nodes[0], run.workflowSnapshot.nodes, run);
      document.body.appendChild(box);
      bindWaitingActions(box);
    })()
  `);
  await settle();

  const panelState = app.evaluate(`
    (() => {
      const box = document.getElementById('testDynamicFreezeBox');
      const addInput = box.querySelector('[data-freeze-add-repo]');
      const addBtn = box.querySelector('[data-freeze-add-btn]');
      addInput.value = 'acme/team/deploy-svc';
      addBtn.click();
      return {
        text: box.textContent,
        rows: box.querySelectorAll('[data-repo-freeze-row]').length,
      };
    })()
  `);
  assert.equal(panelState.rows, 2);
  assert.match(panelState.text, /acme\/team\/chat-svc/);
  assert.match(panelState.text, /acme\/team\/deploy-svc/);
  assert.match(panelState.text, /审批后自动登记/);

  app.evaluate(`document.querySelector('#testDynamicFreezeBox [data-approve]').click()`);
  await settle();

  const approveCall = app.router.calls.find((c) => c.method === 'POST' && c.path === '/api/runs/run-dyn-ui/approve');
  assert.ok(approveCall, 'expected POST /approve call');
  assert.equal(approveCall.body.nodeId, 'approve-plan');
  assert.equal(approveCall.body.repositories.length, 2);
  assert.equal(approveCall.body.repositories[0].project, 'acme/team/chat-svc');
  assert.equal(approveCall.body.repositories[1].project, 'acme/team/deploy-svc');
});

test('delivery approval card highlights runtime-expanded repositories', async (t) => {
  const app = await loadApp();
  t.after(app.close);

  const html = app.evaluate(`
    (() => {
      const run = {
        id: 'run-delivery-1',
        status: 'waiting',
        workflowId: 'wf-dyn',
        executionContext: { repositoryBindingState: 'frozen' },
        repositories: [
          { repositoryId: 'r1', name: 'chat-svc', baseBranch: 'feature-130', workBranch: 'feature/req-48', bindingSource: 'approval_freeze' },
          { repositoryId: 'r2', name: 'deploy-svc', baseBranch: 'feature-130', workBranch: 'feature/req-48', bindingSource: 'runtime_expanded', addedByNodeId: 'implement', reason: 'Updated Helm values' },
        ],
        workflowSnapshot: {
          id: 'wf-dyn',
          name: 'Dynamic Delivery',
          dynamicRepositories: true,
          nodes: [{ id: 'approve-delivery', name: 'Delivery Approval', type: 'approval' }],
          edges: [],
        },
        nodes: { 'approve-delivery': { status: 'waiting_approval', attempt: 1 } },
      };
      return humanDecisionPanelHTML(run.id, 'approve-delivery', run.nodes['approve-delivery'], run.workflowSnapshot.nodes[0], run.workflowSnapshot.nodes, run);
    })()
  `);

  assert.match(html, /data-repo-expanded-audit/);
  assert.match(html, /deploy-svc/);
  assert.match(html, /implement/);
  assert.match(html, /Updated Helm values/);
});
