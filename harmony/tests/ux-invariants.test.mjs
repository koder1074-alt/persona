import test from 'node:test';
import assert from 'node:assert/strict';
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { registerHooks, stripTypeScriptTypes } from 'node:module';
import { resolveArkTSImport } from './support/arkts-import.mjs';
import './support/client-model-host.mjs';

/**
 * Wave 1 B4 Part 2 (#40625): HarmonyOS local host verification aligned with docs/review/ux-invariants.md
 * (U1-U6, R4-R5) and harmony/REVIEW.md.
 *
 * Applicability boundaries (no overclaim):
 * - This suite runs real HarmonyOS production modules under harmony/entry/src/main/ets on Node.js 24 through
 *   Node's TypeScript stripping and the repository's existing ArkTS import hooks. It does not build a HAP, run on
 *   an emulator or device, exercise ArkUI layout, gestures, rendering or focus, invoke the NAPI Rust core, or talk
 *   to a real Hub. Device-only checks stay with the entry@ohosTest suites (for example
 *   PerformanceAndLeaks.test.ets) and the light/dark device matrix in docs/harmony/harmony.md. No screenshots,
 *   recordings or image baselines are written or committed.
 * - U1 is verified through core/ExecutionPermission.ts and the real AssistantFeedModel/AssistantPlanController
 *   permission preview, owner confirmation, permission-start and permission_preview_changed recheck path,
 *   including the three committed spec/fixtures/counterexamples/u1-*.json fixtures.
 * - U2 is verified through InteractionDecision, AgentDecisionQueue and ClientModel/ClientInteractionController
 *   pending-decision reconciliation, including that settled cards never resurrect from a stale open snapshot.
 * - U3 is verified through Domain transcript projection, BackgroundActivity round splitting, UnifiedBackgroundFold,
 *   SupervisionActivity, AgentEvents and BubbleFold, including cross-locale Interrupted notices and supervision
 *   marker stripping.
 * - U4 is verified through ConversationReading, ConversationTimeline, ChatSendFeedback, ClientModel optimistic
 *   outbox reconciliation and AllChatActions archive, including archive Undo and case-variant echo reconciliation.
 * - U5 is verified through Markdown.ts, StreamMarkdown.ts, CardActions.ts, ViewExpr.ts and AssistantHTMLCard.ts,
 *   including the shared spec/fixtures/markdown/strikethrough.json and spec/fixtures/stream-chunks/split.json
 *   fixtures. Harmony's documented non-strikethrough baseline means only the single-tilde/literal Markdown cases
 *   are asserted here; the three double-tilde cases belong to clients that render double-tilde strikethrough.
 * - U6 is verified through UIPlacementProjection, ConversationPlacements, SecondaryPlacements and the
 *   spec/ui-governance/slots.json binding paths.
 * - R4 is verified with deterministic bounded work, output, chunk and cache assertions on large inputs, without
 *   wall-clock timing thresholds or sleeps. R5 Web CLS/INP and client smoothness budgets stay with the hosted Web
 *   e2e suites and the scripts/ci/changed_ratchets.py --ui-only and scripts/ci/ui_placement_ratchet.py gates.
 */

const ETS_ROOT = new URL('../entry/src/main/ets/', import.meta.url);
const REPO_ROOT = new URL('../../', import.meta.url);

const ARKTS_TARGET_MODELS = new Set([
  'AssistantFeed.ets',
  'AssistantPlanController.ets',
  'AssistantTodoController.ets',
  'AssistantFeedActions.ets',
  'AssistantReceipt.ets',
  'BriefRowActions.ets',
  'TaskRouteCompat.ets',
  'TodoDomainRead.ets',
  'SessionArchive.ets',
  'ConversationTrayWire.ets',
  'Wire.ets',
  'AgentDecisionQueue.ets',
  'InteractionDecision.ets',
  'AllChatActions.ets',
  'ConversationMembership.ets',
]);

registerHooks({
  resolve(specifier, context, next) {
    const parent = context.parentURL || '';
    if (parent.endsWith('/StreamMarkdown.ts') && specifier === './Markdown') {
      return resolveArkTSImport(specifier, parent);
    }
    if ((parent.endsWith('/core/UIPlacementProjection.ts') || parent.endsWith('/core/UIPlacementResolve.ts') ||
      parent.endsWith('/core/ConversationPlacements.ts') ||
      parent.endsWith('/core/SecondaryPlacements.ts')) && specifier.startsWith('.')) {
      return resolveArkTSImport(specifier, parent);
    }
    const parentName = parent.split('/').pop() || '';
    if (ARKTS_TARGET_MODELS.has(parentName)) {
      if (specifier === '../platform/HubTransport') return { url: 'ux-invariant-stub:hub-transport', shortCircuit: true };
      if (specifier.startsWith('.')) return resolveArkTSImport(specifier, parent);
    }
    return next(specifier, context);
  },
  load(url, context, next) {
    if (url === 'ux-invariant-stub:hub-transport') {
      return {
        format: 'module',
        shortCircuit: true,
        source: 'export class HttpFailure extends Error { constructor(status = 0, code = "") { super(code || "failed"); this.status = status; this.code = code; } }',
      };
    }
    // The snapshot worker keeps its own @Concurrent loader in support/session-snapshot-taskpool.mjs.
    if (url.endsWith('/SessionSnapshotWorker.ets')) return next(url, context);
    if (url.endsWith('.ets')) {
      const source = readFileSync(new URL(url), 'utf8')
        .replace(/@ObservedV2\s*/g, '')
        .replace(/@Trace\s+/g, '');
      return { format: 'module', shortCircuit: true, source: stripTypeScriptTypes(source) };
    }
    return next(url, context);
  },
});

const importCore = (name) => import(new URL(`core/${name}`, ETS_ROOT).href);
const importModel = (name) => import(new URL(`models/${name}`, ETS_ROOT).href);

const ExecutionPermission = await importCore('ExecutionPermission.ts');
const ApprovalWait = await importCore('ApprovalWait.ts');
const WorkPresentation = await importCore('WorkPresentation.ts');
const BubbleFold = await importCore('BubbleFold.ts');
const UnifiedBackgroundFold = await importCore('UnifiedBackgroundFold.ts');
const BackgroundActivity = await importCore('BackgroundActivity.ts');
const Domain = await importCore('Domain.ts');
const SupervisionActivity = await importCore('SupervisionActivity.ts');
const AgentEvents = await importCore('AgentEvents.ts');
const ConversationReading = await importCore('ConversationReading.ts');
const ConversationTimeline = await importCore('ConversationTimeline.ts');
const ChatSendFeedbackModule = await importCore('ChatSendFeedback.ts');
const Markdown = await importCore('Markdown.ts');
const StreamMarkdown = await importCore('StreamMarkdown.ts');
const CardActions = await importCore('CardActions.ts');
const ViewExpr = await importCore('ViewExpr.ts');
const AssistantHTMLCard = await importCore('AssistantHTMLCard.ts');
const UIPlacementProjection = await importCore('UIPlacementProjection.ts');
const ConversationPlacements = await importCore('ConversationPlacements.ts');
const SecondaryPlacements = await importCore('SecondaryPlacements.ts');

const { ClientModel } = await importModel('ClientModel.ets');
const { AssistantFeedModel } = await importModel('AssistantFeed.ets');
const { AgentDecisionQueue } = await importModel('AgentDecisionQueue.ets');
const InteractionDecision = await importModel('InteractionDecision.ets');
const { AllChatActions, ChatActionTarget } = await importModel('AllChatActions.ets');
const { HubProfile, ResourceRow } = await importModel('Wire.ets');
const { stopClientTimers } = await import('./support/test-resources.mjs');

const readJson = (url) => JSON.parse(readFileSync(url, 'utf8'));
const flush = () => new Promise((resolve) => setImmediate(resolve));
const startPostCount = (repository) => repository.calls.filter(
  (call) => call.method === 'POST' && call.path.split('?')[0].endsWith('/permission-start')
).length;

// ---------------------------------------------------------------------------
// U1: What you see is what you approve
// ---------------------------------------------------------------------------

function unverifiedPreview(overrides = {}) {
  return {
    requested: 'bypassPermissions',
    effective: '',
    source: 'launcher',
    reason: 'unverified',
    unverified_cause: 'agent_unknown',
    owner_confirmable: true,
    revision: 'rev-1',
    allowed_modes: [],
    machine: 'mac',
    workspace: '/project/a',
    launcher: 'cc-wrap',
    host: 'herdr',
    agent: 'claude',
    ...overrides,
  };
}

function makePlanRecord(id = 'plan-a') {
  return {
    id,
    conversation: 'conv-1',
    manager: 'work',
    state: 'open',
    tasks: [{ id: id + '-t0', title: 'Task 0', machine: 'mac', cwd: '/project/a', permission: 'bypassPermissions' }],
  };
}

async function openFeedWithPlan(handler, options = {}) {
  const row = new ResourceRow('conv-1', 'Conversation', 'conversation');
  row.manager = 'work';
  const plans = options.plans || [makePlanRecord('plan-a')];
  const state = {
    epoch: 7,
    manager: 'work',
    canApprove: true,
    selected: row,
    blocked: new Set(),
    features: options.features ?? ['permissions.task-plan-preview'],
  };
  const repository = {
    owner: state.manager,
    calls: [],
    async call(reqPath, method = 'GET', body = {}, op = '', admit) {
      const call = { path: reqPath, method, body, op, admit, repository: this };
      this.calls.push(call);
      if (reqPath.includes('/plans?') || reqPath.endsWith('/plans')) return { plans };
      if (method === 'GET' && /\/task-plans\/[^/?]+/.test(reqPath)) {
        const pid = reqPath.split('?')[0].split('/').pop();
        const found = plans.find((plan) => plan.id === pid);
        return found ? { plan: found } : {};
      }
      if (reqPath.includes('/todos')) return { todos: [] };
      if (reqPath.includes('/feed')) return { items: [], next_cursor: '' };
      if (handler) return handler(call, state);
      return {};
    },
  };
  const model = {
    profile: { manager: state.manager },
    sessions: [],
    machines: [],
    features: state.features,
    scope() { return 'hub:' + state.manager; },
    connectionGeneration() { return state.epoch; },
    owns(generation, scope) { return generation === state.epoch && scope === this.scope(); },
    target(targetRow = state.selected) { return JSON.stringify([this.scope(), targetRow.kind, targetRow.machine, targetRow.id]); },
    repo() { return repository; },
    canApprove() { return state.canApprove; },
    operationBlocked(reqPath) { return state.blocked.has(reqPath); },
    machineName(id) { return id; },
    observeEvents() { return () => {}; },
  };
  const feed = new AssistantFeedModel();
  await feed.open(model, row, false);
  const planMap = {};
  const freshIds = [];
  for (const plan of plans) {
    planMap[plan.id] = plan;
    freshIds.push(plan.id);
  }
  feed.plans = planMap;
  feed.freshPlanIds = freshIds;
  feed.hasLoaded = true;
  repository.calls.length = 0;
  return { feed, repository, model, state };
}

test('U1: permission preview revisions fail closed for missing, empty, whitespace, stale and mismatched confirmations', async () => {
  const missing = ExecutionPermission.parseTaskPermissionPreview(unverifiedPreview({ revision: undefined }));
  const empty = ExecutionPermission.parseTaskPermissionPreview(unverifiedPreview({ revision: '' }));
  const blank = ExecutionPermission.parseTaskPermissionPreview(unverifiedPreview({ revision: ' \t\n ' }));
  const offline = ExecutionPermission.parseTaskPermissionPreview(
    unverifiedPreview({ revision: 'rev-1', unverified_cause: 'computer_offline', owner_confirmable: false })
  );
  const malformedCause = ExecutionPermission.parseTaskPermissionPreview(
    unverifiedPreview({ revision: 'rev-1', unverified_cause: 'future_cause' })
  );
  const valid = ExecutionPermission.parseTaskPermissionPreview(unverifiedPreview({ revision: 'rev-1' }));

  for (const [label, row] of [['missing', missing], ['empty', empty], ['whitespace', blank], ['offline', offline], ['malformed cause', malformedCause]]) {
    assert.equal(ExecutionPermission.isOwnerConfirmablePreview(row), false, label + ' must not be owner-confirmable');
  }
  assert.equal(ExecutionPermission.isOwnerConfirmablePreview(valid), true);
  assert.equal(ExecutionPermission.isOwnerConfirmablePreview({ ...valid, requested: 'plan' }), false);
  assert.equal(ExecutionPermission.isOwnerConfirmablePreview({ ...valid, reason: 'readonly' }), false);

  // A wire round-trip never re-emits owner_confirmable for a cause that does not allow owner confirmation.
  assert.equal(Object.hasOwn(ExecutionPermission.previewToWireObject(offline), 'owner_confirmable'), false);
  assert.equal(Object.hasOwn(ExecutionPermission.previewToWireObject(malformedCause), 'owner_confirmable'), false);

  const review = ExecutionPermission.parsePlanPermissionReview({
    permissions: [
      unverifiedPreview({ revision: 'rev-a' }),
      unverifiedPreview({ revision: 'rev-b' }),
    ],
    ready_count: 0,
    blocked_count: 2,
  });
  assert.deepEqual(ExecutionPermission.ownerConfirmedRowIndices(review, { '0': 'rev-a' }), [0]);
  assert.deepEqual(ExecutionPermission.ownerConfirmedRowIndices(review, { '0': 'rev-stale', '1': 'rev-b' }), [1]);
  assert.deepEqual(ExecutionPermission.ownerConfirmedRowIndices(review, { '0': '', '1': 'rev-b' }), [1]);

  const invalidCases = [
    ['missing revision', unverifiedPreview({ revision: undefined }), ''],
    ['empty revision', unverifiedPreview({ revision: '' }), ''],
    ['whitespace revision', unverifiedPreview({ revision: ' \t\n ' }), ' \t\n '],
    ['stale revision', unverifiedPreview({ revision: 'rev-1' }), 'rev-0'],
    ['unconfirmable cause', unverifiedPreview({ revision: 'rev-1', unverified_cause: 'computer_offline', owner_confirmable: false }), 'rev-1'],
    ['plan requested mode', unverifiedPreview({ revision: 'rev-1', requested: 'plan' }), 'rev-1'],
  ];
  for (const [label, row, storedRevision] of invalidCases) {
    const { feed, repository } = await openFeedWithPlan(async (call) => {
      if (call.path.split('?')[0].endsWith('/permission-preview')) {
        return { permissions: [row], ready_count: 0, blocked_count: 1 };
      }
      return {};
    });
    try {
      assert.equal(await feed.previewPlanPermissions('plan-a'), true, label + ' preview');
      feed.setPlanOwnerConfirmed('plan-a', 0, storedRevision);
      const permissions = feed.planPermissionPreview('plan-a').permissions;
      assert.equal(await feed.startPlan('plan-a', false, undefined, '', permissions, false, [0]), false, label + ' must refuse');
      assert.equal(feed.planActionError('plan-a'), 'request_updated', label + ' error');
      assert.equal(startPostCount(repository), 0, label + ' must not send permission-start');
    } finally {
      feed.close();
    }
  }

  // A confirmation for row 0 cannot authorize row 1, even when both rows are individually confirmable.
  const twoRows = [
    ExecutionPermission.parseTaskPermissionPreview(unverifiedPreview({ revision: 'rev-a' })),
    ExecutionPermission.parseTaskPermissionPreview(unverifiedPreview({ revision: 'rev-b' })),
  ];
  const twoRowReview = ExecutionPermission.parsePlanPermissionReview({
    permissions: [unverifiedPreview({ revision: 'rev-a' }), unverifiedPreview({ revision: 'rev-b' })],
    ready_count: 0,
    blocked_count: 2,
  });
  const { feed, repository } = await openFeedWithPlan(async (call) => {
    if (call.path.split('?')[0].endsWith('/permission-preview')) {
      return { permissions: [unverifiedPreview({ revision: 'rev-a' }), unverifiedPreview({ revision: 'rev-b' })], ready_count: 0, blocked_count: 2 };
    }
    return {};
  });
  try {
    assert.equal(await feed.previewPlanPermissions('plan-a'), true);
    feed.setPlanOwnerConfirmed('plan-a', 0, 'rev-a');
    const permissions = twoRows.map((row) => ExecutionPermission.previewToWireObject(row));
    assert.equal(await feed.startPlan('plan-a', false, undefined, '', permissions, false, [1]), false);
    assert.equal(feed.planActionError('plan-a'), 'request_updated');
    assert.equal(startPostCount(repository), 0);
  } finally {
    feed.close();
  }
  assert.equal(ExecutionPermission.computePlanStartReadiness(twoRowReview, 2, { '0': 'rev-a' }).confirmedIndices.length, 1);
});

test('U1: shared u1 counterexample fixtures are refused fail-closed with one preview recheck', async () => {
  const fixtureDir = new URL('../../spec/fixtures/counterexamples/', import.meta.url);
  const files = readdirSync(fixtureDir).filter((name) => name.startsWith('u1-') && name.endsWith('.json')).sort();
  assert.ok(files.length >= 3, 'the committed u1 counterexample fixtures are replayed');

  for (const file of files) {
    const fixture = readJson(new URL(file, fixtureDir));
    assert.equal(fixture.schema_version, 1);
    assert.equal(fixture.domain, 'plan-permissions');
    assert.equal(fixture.invariant, 'U1');
    assert.equal(fixture.expected.outcome, 'refused');

    let initialPreview = null;
    let freshPreview = null;
    let previewCalls = 0;
    let startPosts = 0;
    const confirmations = [];
    const { feed, repository } = await openFeedWithPlan(async (call) => {
      const base = call.path.split('?')[0];
      if (base.endsWith('/permission-preview')) {
        previewCalls++;
        return previewCalls === 1 ? initialPreview : freshPreview;
      }
      if (base.endsWith('/permission-start')) {
        startPosts++;
        throw Object.assign(new Error('permission_preview_changed'), { status: 409, code: 'permission_preview_changed' });
      }
      return {};
    });
    try {
      const id = 'plan-a';
      let displayedRows = null;
      for (const step of fixture.minimized_steps) {
        if (step.kind === 'preview') {
          initialPreview = { permissions: step.rows, ready_count: step.ready_count, blocked_count: step.blocked_count };
          assert.equal(await feed.previewPlanPermissions(id), true, fixture.fixture_id + ' initial preview');
          displayedRows = ExecutionPermission.parsePlanPermissionReview(initialPreview).permissions
            .map((row) => ExecutionPermission.previewToWireObject(row));
        } else if (step.kind === 'confirm') {
          feed.setPlanOwnerConfirmed(id, step.index, displayedRows[step.index].revision);
          confirmations.push(step.index);
        } else if (step.kind === 'server_refresh') {
          freshPreview = { permissions: step.rows, ready_count: step.ready_count, blocked_count: step.blocked_count };
        } else if (step.kind === 'start') {
          assert.equal(await feed.startPlan(id, false, undefined, '', displayedRows, false, confirmations), false,
            fixture.fixture_id + ' must be refused');
        }
      }
      assert.equal(startPosts, 1, fixture.fixture_id + ' sends one start attempt only');
      assert.equal(previewCalls, 2, fixture.fixture_id + ' rechecks the fresh preview once');
      assert.deepEqual(feed.planOwnerConfirmedFor(id), {}, fixture.fixture_id + ' clears the stale confirmation');
      assert.equal(feed.planPermissionChanged[id], true, fixture.fixture_id + ' flags changed permissions');
      assert.equal(feed.planActionError(id), 'perm_changed_notice', fixture.fixture_id + ' notice');

      const freshReview = ExecutionPermission.parsePlanPermissionReview(freshPreview);
      const staleConfirm = { [String(confirmations[0])]: displayedRows[confirmations[0]].revision };
      const readiness = ExecutionPermission.computePlanStartReadiness(freshReview, 1, staleConfirm);
      assert.equal(readiness.confirmedIndices.length, 0, fixture.fixture_id + ' never reuses the stale confirmation');
      assert.equal(readiness.allBlocked, true, fixture.fixture_id + ' fresh preview stays blocked');
      assert.equal(ExecutionPermission.ownerConfirmedRowIndices(freshReview, staleConfirm).length, 0);

      const freshRows = freshReview.permissions.map((row) => ExecutionPermission.previewToWireObject(row));
      const postsBeforeReplay = startPostCount(repository);
      assert.equal(await feed.startPlan(id, false, undefined, '', freshRows, false, confirmations), false,
        fixture.fixture_id + ' replay must be refused');
      assert.equal(startPostCount(repository), postsBeforeReplay, fixture.fixture_id + ' replay sends no start request');
    } finally {
      feed.close();
    }
  }
});

test('U1: one valid confirmation sends one permission-start and is never replayed', async () => {
  // Duplicate confirm indices are deduplicated before the wire body is built.
  {
    const { feed, repository } = await openFeedWithPlan(async (call) => {
      const base = call.path.split('?')[0];
      if (base.endsWith('/permission-preview')) return { permissions: [unverifiedPreview()], ready_count: 0, blocked_count: 1 };
      if (base.endsWith('/permission-start')) return { plan: { ...makePlanRecord('plan-a'), state: 'started' } };
      return {};
    });
    try {
      assert.equal(await feed.previewPlanPermissions('plan-a'), true);
      feed.setPlanOwnerConfirmed('plan-a', 0, 'rev-1');
      const permissions = feed.planPermissionPreview('plan-a').permissions;
      assert.equal(await feed.startPlan('plan-a', false, undefined, '', permissions, false, [0, 0]), true);
      const starts = repository.calls.filter((call) => call.path.split('?')[0].endsWith('/permission-start'));
      assert.equal(starts.length, 1);
      assert.deepEqual(starts[0].body.confirm_unverified, [0]);
      assert.deepEqual(feed.planOwnerConfirmedFor('plan-a'), {});
      const posts = startPostCount(repository);
      assert.equal(await feed.startPlan('plan-a', false, undefined, '', permissions, false, [0]), false, 'a started plan cannot replay');
      assert.equal(startPostCount(repository), posts);
    } finally {
      feed.close();
    }
  }

  // Two concurrent attempts from the same confirmed preview record one decision.
  {
    const startGate = Promise.withResolvers();
    let starts = 0;
    const { feed, repository } = await openFeedWithPlan(async (call) => {
      const base = call.path.split('?')[0];
      if (base.endsWith('/permission-preview')) return { permissions: [unverifiedPreview()], ready_count: 0, blocked_count: 1 };
      if (base.endsWith('/permission-start')) {
        starts++;
        return startGate.promise.then(() => ({ plan: { ...makePlanRecord('plan-a'), state: 'started' } }));
      }
      return {};
    });
    try {
      assert.equal(await feed.previewPlanPermissions('plan-a'), true);
      feed.setPlanOwnerConfirmed('plan-a', 0, 'rev-1');
      const permissions = feed.planPermissionPreview('plan-a').permissions;
      const first = feed.startPlan('plan-a', false, undefined, '', permissions, false, [0]);
      const second = feed.startPlan('plan-a', false, undefined, '', permissions, false, [0]);
      await flush();
      assert.equal(starts, 1, 'only one permission-start is in flight');
      startGate.resolve();
      const results = await Promise.all([first, second]);
      assert.deepEqual(results.slice().sort(), [false, true], 'one attempt records the decision, the other retires');
      assert.equal(startPostCount(repository), 1);
    } finally {
      feed.close();
    }
  }
});

// ---------------------------------------------------------------------------
// U2: Native approval cards and terminal screen cards are mutually exclusive
// ---------------------------------------------------------------------------

function decisionFrom(interaction, extra = {}) {
  return InteractionDecision.decodeInteractionDecision({ interaction, ...extra });
}

test('U2: only open cards are pending and changed screen revisions cannot be answered', () => {
  const openPermission = decisionFrom({
    id: 'perm-1', kind: 'permission', machine_id: 'mac', session_id: 's', tool_name: 'Bash',
    tool_input: { command: 'ls' }, created_at: '2026-12-01T08:00:01Z',
  });
  const openQuestion = decisionFrom({
    id: 'q-1', kind: 'question', machine_id: 'mac', session_id: 's',
    questions: [{ question: 'Proceed?', options: [{ label: 'Yes' }] }], created_at: '2026-12-01T08:00:02Z',
  });
  const settled = ['resolved', 'closed', 'dismissed', 'expired', 'cancelled', 'ended'].map((status) => decisionFrom({
    id: 'settled-' + status, kind: 'permission', machine_id: 'mac', session_id: 's', status,
    tool_name: 'Bash', tool_input: { command: 'ls' },
  }));
  for (const card of settled) {
    assert.equal(InteractionDecision.interactionIsOpen(card), false, card.id + ' is settled');
    assert.equal(InteractionDecision.interactionCanSubmit(card), false, card.id + ' cannot be submitted');
  }
  assert.equal(InteractionDecision.interactionIsOpen(openPermission), true);
  const pending = InteractionDecision.agentPendingCards([...settled, openQuestion, openPermission]);
  assert.deepEqual(pending.map((card) => card.id), ['perm-1', 'q-1'], 'settled cards never enter the pending stack');

  const screen = decisionFrom({
    id: 'scr_mac_s_1', kind: 'screen', machine_id: 'mac', session_id: 's',
    screen: 'Continue?', dialog: { rev: 'rev-7', question: 'Continue?', options: [{ key: 'continue_key', label: 'Continue' }] },
  });
  assert.equal(screen.revision, 'rev-7');
  assert.equal(InteractionDecision.interactionIsOpen(screen), true);
  assert.deepEqual(InteractionDecision.interactionResolution(screen, 'continue_key', {}, 'rev-7'), { option: 'continue_key' });
  assert.throws(() => InteractionDecision.interactionResolution(screen, 'continue_key', {}, 'rev-6'), /request_updated/);
  const staleScreen = { ...screen, revision: 'rev-6' };
  assert.throws(() => InteractionDecision.interactionResolution(staleScreen, 'continue_key', {}, 'rev-7'), /request_updated/);
  assert.throws(() => InteractionDecision.interactionResolution({ ...screen, status: 'resolved' }, 'continue_key', {}, 'rev-7'), /not_pending/);
});

test('U2: settled cards stay out of AgentDecisionQueue across reconnect snapshots', async () => {
  const row = ResourceRow.from({ id: 's', session_id: 's', manager: 'assistant', machine_id: 'machine' }, 'session');
  row.group = 'one';
  const openPermission = {
    id: 'perm', kind: 'permission', machine_id: 'machine', session_id: 's',
    tool_name: 'Bash', tool_input: { command: 'ls' }, created_at: '2026-12-01T08:00:01Z',
  };
  const resolvedScreen = {
    id: 'scr', kind: 'screen', status: 'resolved', machine_id: 'machine', session_id: 's',
    screen: 'Allow?', created_at: '2026-12-01T08:00:00Z',
  };
  const expiredQuestion = {
    id: 'expired-q', kind: 'question', status: 'expired', machine_id: 'machine', session_id: 's',
    questions: [{ question: 'Old?', options: [{ label: 'Yes' }] }],
  };
  const state = { rows: [openPermission, resolvedScreen, expiredQuestion], writes: 0 };
  const repo = {
    async decisions() { return structuredClone(state.rows); },
    async resolve(request, action, values, op, admit) {
      assert.equal(admit(), true);
      state.writes++;
      state.rows = [];
      return {};
    },
  };
  const owner = {
    connected: true,
    profile: { manager: 'assistant', id: 'one' },
    connectionGeneration() { return 1; },
    scope() { return 'one'; },
    owns(epoch, scope) { return epoch === 1 && scope === 'one'; },
    repo() { return repo; },
    canApproveSession() { return true; },
    operationBlocked() { return false; },
  };
  const root = {
    connectionGeneration: () => 1,
    scope: () => 'root',
    owns: (epoch, scope) => epoch === 1 && scope === 'root',
    directoryOwners: () => [owner],
    directoryOwnerFor: (candidate) => candidate.group === 'one' ? owner : undefined,
  };
  const queue = new AgentDecisionQueue();
  await queue.reload(root);
  assert.deepEqual(queue.cards.map((card) => card.request.id), ['perm'], 'settled screen and expired question stay out');
  const card = queue.forSession(root, row)[0];
  assert.ok(card);
  assert.deepEqual(card.quickOptions(), ['allow', 'deny']);
  await queue.answer(root, row, card, 'allow', 'op', () => true);
  assert.equal(state.writes, 1);
  assert.equal(card.request.status, 'resolved');
  assert.deepEqual(queue.cards, []);

  // A stale reconnect snapshot still lists the answered card as open; the acknowledgement keeps it settled.
  state.rows = [openPermission];
  await queue.reload(root);
  assert.deepEqual(queue.cards, [], 'a settled card never resurrects after reload');
  assert.deepEqual(queue.forSession(root, row), []);
});

function pendingModelFixture() {
  const model = new ClientModel();
  model.profile = new HubProfile('synthetic-hub');
  model.profile.manager = 'personal';
  model.selected = new ResourceRow('chat-one', 'Chat', 'session');
  model.selected.machine = 'machine-one';
  model.selected.session = 'chat-one';
  model.connected = true;
  model.decisionRefreshSequence = 1;
  return model;
}

test('U2: reconnect reconciliation preserves locally resolved and pending cards', () => {
  const model = pendingModelFixture();
  try {
    const rawOpen = {
      id: 'ix-1', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z',
    };
    const replace = () => model.replacePendingDecisions(
      [rawOpen], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1
    );
    replace();
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open']);
    model.pendingDecisions[0].status = 'resolved';
    replace();
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved'], 'a resolved card stays resolved');
    model.pendingDecisions[0].status = 'pending';
    replace();
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['pending'], 'a pending card stays pending');
    model.replacePendingDecisions([], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1);
    assert.deepEqual(model.pendingDecisions, [], 'an empty snapshot clears the cards');
  } finally {
    stopClientTimers(model);
  }
});

test('U2: expired and cancelled cards never resurrect from a stale open snapshot', () => {
  // ClientInteractionController.replacePendingDecisions keeps every settled card when an incoming snapshot
  // still lists the same request as open: locally resolved or pending cards, server-side expired cards whose
  // raw payload flips back to open, and locally cancelled cards. None of them re-enter the agent pending stack.
  const model = pendingModelFixture();
  try {
    const rawOpen = {
      id: 'ix-exp', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z',
    };
    const rawExpired = { ...rawOpen, status: 'expired' };
    const replace = (raw) => model.replacePendingDecisions(
      [raw], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1
    );
    replace(rawExpired);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace(rawOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
      'an expired card keeps its settled status when a stale open snapshot arrives');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), [],
      'an expired card stays out of the pending stack');

    replace(rawOpen);
    model.pendingDecisions[0].status = 'cancelled';
    replace(rawOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a locally cancelled card keeps its settled status when the same open snapshot arrives');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), [],
      'a cancelled card stays out of the pending stack');

    for (const settled of ['resolved', 'pending', 'closed', 'dismissed', 'ended']) {
      replace(rawOpen);
      model.pendingDecisions[0].status = settled;
      replace(rawOpen);
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), [settled],
        'a ' + settled + ' card keeps its settled status when a stale open snapshot arrives');
      if (settled !== 'pending') {
        assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), [],
          'a ' + settled + ' card stays out of the pending stack');
      }
    }
  } finally {
    stopClientTimers(model);
  }
});

test('U2: stale open snapshots with reordered keys never resurrect settled cards', () => {
  // The payload comparison ignores JSON object key order at every depth, while array order and nested
  // status fields inside prompt/options/details remain payload differences. A changed payload or revision
  // is still a different request and replaces the settled card.
  const model = pendingModelFixture();
  try {
    const replace = (raw) => model.replacePendingDecisions(
      [raw], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1
    );
    const rawOpen = {
      id: 'ix-order', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z',
    };
    const rawExpired = { ...rawOpen, status: 'expired' };
    const reorderedOpen = {
      created_at: rawOpen.created_at, session_id: rawOpen.session_id,
      machine_id: rawOpen.machine_id, kind: rawOpen.kind, id: rawOpen.id,
    };
    replace(rawExpired);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace(reorderedOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
      'reordered top-level keys do not resurrect an expired card');

    const nestedExpired = {
      interaction: {
        id: 'ix-nested', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
        created_at: '2026-12-01T00:00:00Z', status: 'expired',
      },
    };
    const nestedReorderedOpen = {
      interaction: {
        created_at: '2026-12-01T00:00:00Z', session_id: 'chat-one', machine_id: 'machine-one',
        kind: 'permission', id: 'ix-nested',
      },
    };
    replace(nestedExpired);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace(nestedReorderedOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
      'reordered nested interaction keys do not resurrect an expired card');
    model.pendingDecisions[0].status = 'cancelled';
    replace(nestedReorderedOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a locally cancelled card survives a reordered stale open snapshot');

    const nestedDetailsExpired = {
      interaction: {
        id: 'ix-details', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
        created_at: '2026-12-01T00:00:00Z', status: 'expired', details: { status: 'before' },
      },
    };
    const nestedDetailsOpen = {
      interaction: {
        id: 'ix-details', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
        created_at: '2026-12-01T00:00:00Z', details: { status: 'after' },
      },
    };
    replace(nestedDetailsExpired);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace(nestedDetailsOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'nested details.status remains a payload difference');

    const nestedOptionsExpired = {
      interaction: {
        id: 'ix-options', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
        created_at: '2026-12-01T00:00:00Z', status: 'expired', options: ['a', 'b'],
      },
    };
    const nestedOptionsReordered = {
      interaction: {
        id: 'ix-options', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
        created_at: '2026-12-01T00:00:00Z', options: ['b', 'a'],
      },
    };
    replace(nestedOptionsExpired);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace(nestedOptionsReordered);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'array order remains a payload difference');

    replace(nestedExpired);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    const changedPayload = {
      interaction: { ...nestedReorderedOpen.interaction, summary: 'changed' },
    };
    replace(changedPayload);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'a changed payload replaces the settled card');
    assert.equal(model.pendingDecisions[0].prompt, 'changed');

    replace(nestedExpired);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace({ ...nestedReorderedOpen, revision: 'rev-2' });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'a changed revision replaces the settled card');
    assert.equal(model.pendingDecisions[0].revision, 'rev-2');
  } finally {
    stopClientTimers(model);
  }
});

test('U2: outcome-only settlement metadata keeps settled cards fenced against delayed stale open snapshots', () => {
  // InteractionRecord (server/internal/db/interactions.go) and the history wire serialize outcome-only
  // settlement metadata beside the interaction payload: status, resolution, resolved_at, ended_by,
  // answered_via, reanswerable and the flat answered_by. A delayed stale open snapshot of the same
  // occurrence and revision that omits or alters any of them must still hit the settled-card guard.
  const model = pendingModelFixture();
  try {
    const replace = (raw) => model.replacePendingDecisions(
      [raw], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1
    );
    const rawOpen = {
      id: 'ix-outcome', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z', tool_name: 'Bash', summary: 'Check status',
      tool_input: { command: 'git status' },
    };
    const answeredVia = {
      kind: 'device', device_id: 'dev-1', device: 'Phone', platform: 'harmonyos', role: 'full', owner: true,
    };
    const metadata = {
      resolved_at: '2026-12-01T00:05:00Z',
      ended_by: 'device',
      answered_via: answeredVia,
      reanswerable: true,
      answered_by: 'assistant',
      resolution: { answers: { 'Check status': 'yes' }, answered_by: 'assistant', reason: 'ok' },
    };
    const altered = {
      resolved_at: '2026-12-02T00:00:00Z',
      ended_by: 'assistant',
      answered_via: { kind: 'channel', channel: 'lark' },
      reanswerable: false,
      answered_by: 'device',
      resolution: { allow: true },
    };

    for (const field of Object.keys(metadata)) {
      replace({ ...rawOpen, status: 'expired', [field]: metadata[field] });
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
        'a settled snapshot carrying ' + field + ' starts settled');
      replace(rawOpen);
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
        'a delayed stale open snapshot omitting ' + field + ' never resurrects the card');
      assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), [],
        'omitting ' + field + ' keeps the card out of the pending stack');
      assert.equal(model.decision, undefined, 'omitting ' + field + ' leaves no blocking decision');
      replace({ ...rawOpen, [field]: altered[field] });
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
        'a delayed stale open snapshot altering ' + field + ' never resurrects the card');
      assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), [],
        'altering ' + field + ' keeps the card out of the pending stack');
    }

    replace({ ...rawOpen, status: 'expired', ...metadata });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace(rawOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
      'omitting every outcome-only settlement field keeps the settled card fenced');
    assert.equal(model.decision, undefined, 'the fenced card is not actionable');
    replace({ ...rawOpen, ...altered });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'],
      'altering every outcome-only settlement field keeps the settled card fenced');
    assert.equal(model.decision, undefined, 'the altered stale card is not actionable');

    for (const settled of ['resolved', 'closed', 'dismissed', 'expired', 'ended']) {
      replace({ ...rawOpen, status: settled, ...metadata });
      replace({ ...rawOpen });
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), [settled],
        'a ' + settled + ' card with outcome metadata refuses a stale open snapshot that omits it');
      replace({ ...rawOpen, ...altered });
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), [settled],
        'a ' + settled + ' card with outcome metadata refuses a stale open snapshot that alters it');
      assert.equal(model.decision, undefined, 'a ' + settled + ' card with outcome metadata stays non-blocking');
    }

    // A cancelled card with a recorded resolution keeps its settlement when the stale open snapshot drops
    // both the resolution and the other outcome-only metadata.
    const cancelledOpen = { ...rawOpen, id: 'ix-outcome-cancelled' };
    replace({
      ...cancelledOpen, status: 'cancelled', resolution: { cancel: true },
      resolved_at: metadata.resolved_at, ended_by: 'expired', answered_via: answeredVia,
      reanswerable: false, answered_by: 'device',
    });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled']);
    replace(cancelledOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a cancelled card with a recorded resolution stays settled when stale metadata disappears');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), []);
    assert.equal(model.decision, undefined);

    // Nested InteractionRecord shapes: outcome-only metadata on the envelope and inside interaction.
    const rawQuestion = {
      id: 'ix-outcome-question', kind: 'question', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z', tool_name: 'ask_user',
      questions: [{ header: 'Database', question: 'Which database?', options: [{ label: 'PostgreSQL' }, { label: 'SQLite' }] }],
    };
    replace({ interaction: rawQuestion, status: 'resolved', ...metadata });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved']);
    replace({ interaction: rawQuestion });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved'],
      'envelope-level outcome metadata never resurrects a nested settled card');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), []);
    replace({ interaction: rawQuestion, ...altered });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved'],
      'altered envelope-level outcome metadata never resurrects a nested settled card');

    replace({
      interaction: {
        ...rawQuestion, id: 'ix-outcome-question-nested', status: 'resolved',
        resolved_at: metadata.resolved_at, ended_by: metadata.ended_by, answered_via: answeredVia,
        reanswerable: true, answered_by: 'assistant',
        resolution: metadata.resolution,
      },
    });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved']);
    replace({ interaction: { ...rawQuestion, id: 'ix-outcome-question-nested' } });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved'],
      'nested outcome metadata never resurrects a nested settled card');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), []);
    replace({
      interaction: {
        ...rawQuestion, id: 'ix-outcome-question-nested', resolved_at: altered.resolved_at,
        ended_by: altered.ended_by, answered_via: altered.answered_via, reanswerable: false,
        answered_by: 'device', resolution: altered.resolution,
      },
    });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved'],
      'altered nested outcome metadata never resurrects a nested settled card');
  } finally {
    stopClientTimers(model);
  }
});

test('U2: outcome-only settlement metadata never masks real request content, occurrence or revision changes', () => {
  // Excluding outcome-only settlement metadata must keep every request-identity/content field
  // (prompt, options, body, details, reason, created_at, revision, id) strictly compared.
  const model = pendingModelFixture();
  try {
    const replace = (raw) => model.replacePendingDecisions(
      [raw], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1
    );
    const metadata = {
      resolved_at: '2026-12-01T00:05:00Z',
      ended_by: 'device',
      answered_via: { kind: 'device', device_id: 'dev-1', device: 'Phone', platform: 'harmonyos', role: 'full', owner: true },
      reanswerable: true,
      answered_by: 'assistant',
      resolution: { answers: { 'Which database?': 'PostgreSQL' }, answered_by: 'assistant', reason: 'ok' },
    };
    const permissionOpen = {
      id: 'ix-content', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z', tool_name: 'Bash', summary: 'Check status', reason: 'checks repository state',
      tool_input: { command: 'git status' },
    };
    const settledPermission = { ...permissionOpen, status: 'expired', ...metadata };
    const expectReopen = (nextRaw, label, assertRequest) => {
      replace(settledPermission);
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired'], label + ': settled baseline');
      replace(nextRaw);
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'], label + ': reopens the card');
      assert.ok(InteractionDecision.agentPendingCards(model.pendingDecisions).some((card) => card.id === model.pendingDecisions[0].id),
        label + ': returns to the pending stack');
      if (assertRequest) assertRequest(model.pendingDecisions[0]);
    };

    expectReopen({ ...permissionOpen, summary: 'Delete build output' }, 'changed summary',
      (card) => assert.equal(card.prompt, 'Delete build output'));
    expectReopen({ ...permissionOpen, tool_input: { command: 'rm -rf build' } }, 'changed tool_input',
      (card) => assert.ok(card.raw.includes('rm -rf build')));
    expectReopen({ ...permissionOpen, reason: 'different agent reason' }, 'changed request reason',
      (card) => assert.ok(card.raw.includes('different agent reason')));
    expectReopen({ ...permissionOpen, created_at: '2026-12-01T00:00:01Z' }, 'changed occurrence created_at',
      (card) => assert.ok(card.raw.includes('2026-12-01T00:00:01Z')));
    expectReopen({ ...permissionOpen, revision: 'rev-2' }, 'changed revision',
      (card) => assert.equal(card.revision, 'rev-2'));
    expectReopen({ ...permissionOpen, id: 'ix-content-new' }, 'new occurrence id',
      (card) => assert.equal(card.id, 'ix-content-new'));

    // A flat details.status stays a request-content difference rather than being stripped globally.
    replace({ ...permissionOpen, id: 'ix-details-meta', status: 'expired', ...metadata, details: { status: 'before' } });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['expired']);
    replace({ ...permissionOpen, id: 'ix-details-meta', details: { status: 'after' } });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'nested details.status remains request content');
    assert.equal(model.decision?.id, 'ix-details-meta');

    const questionOpen = {
      id: 'ix-question-content', kind: 'question', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z', tool_name: 'ask_user',
      questions: [{ header: 'Database', question: 'Which database?', options: [{ label: 'PostgreSQL' }, { label: 'SQLite' }] }],
    };
    const settledQuestion = { interaction: { ...questionOpen, status: 'resolved', ...metadata }, status: 'resolved' };
    const expectQuestionReopen = (interaction, label) => {
      replace(settledQuestion);
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['resolved'], label + ': settled baseline');
      replace({ interaction });
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'], label + ': reopens the card');
      assert.ok(InteractionDecision.agentPendingCards(model.pendingDecisions).some((card) => card.id === interaction.id),
        label + ': returns to the pending stack');
    };

    const changedQuestion = {
      ...questionOpen,
      questions: [{
        header: 'Database', question: 'Which storage engine?',
        options: [{ label: 'PostgreSQL' }, { label: 'SQLite' }],
      }],
    };
    replace(settledQuestion);
    replace({ interaction: changedQuestion });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'a changed question reopens the settled card');
    assert.equal(model.pendingDecisions[0].fields[0].title, 'Which storage engine?',
      'the reopened card shows the changed question');

    const changedOptions = {
      ...questionOpen,
      questions: [{
        header: 'Database', question: 'Which database?',
        options: [{ label: 'MySQL' }, { label: 'SQLite' }],
      }],
    };
    replace(settledQuestion);
    replace({ interaction: changedOptions });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'changed options reopen the settled card');
    assert.deepEqual(model.pendingDecisions[0].fields[0].choices, ['MySQL', 'SQLite'],
      'the reopened card shows the changed options');

    const changedHeader = {
      ...questionOpen,
      questions: [{ ...questionOpen.questions[0], header: 'Storage' }],
    };
    expectQuestionReopen(changedHeader, 'changed question header');

    const reorderedOptions = {
      ...questionOpen,
      questions: [{
        header: 'Database', question: 'Which database?',
        options: [{ label: 'SQLite' }, { label: 'PostgreSQL' }],
      }],
    };
    expectQuestionReopen(reorderedOptions, 'reordered options');

    // Envelope metadata must not mask a changed nested request either.
    replace({ interaction: questionOpen, status: 'resolved', ...metadata });
    replace({ interaction: changedQuestion });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'envelope outcome metadata never masks a changed nested request payload');
  } finally {
    stopClientTimers(model);
  }
});

test('U2: authoritative server relist reopens a same-occurrence non-resumable cancelled card', () => {
  // server/internal/db/interactions.go InsertInteraction allows a non-resumable occurrence cancelled by
  // startup cleanup (status cancelled with no owner resolution) to be listed as open again under the same
  // created_at, revision and payload apart from status. That authoritative relist returns the card to
  // pending; the stale-open guard must distinguish it from a local or resumable cancellation.
  const model = pendingModelFixture();
  try {
    const replace = (raw) => model.replacePendingDecisions(
      [raw], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1
    );
    const rawOpen = {
      id: 'ix-reopen', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z', tool_name: 'Bash',
    };
    replace({ ...rawOpen, status: 'cancelled' });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled']);
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), [],
      'a server-cancelled non-resumable card is initially out of the pending stack');
    replace(rawOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'the authoritative server relist reopens the same non-resumable cancelled occurrence');
    assert.deepEqual(model.pendingDecisions.map((card) => card.id), ['ix-reopen']);
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions).map((card) => card.id), ['ix-reopen'],
      'the reopened card returns to the pending stack');
    assert.equal(model.decision?.id, 'ix-reopen', 'the reopened card is blocking again');

    // The nested envelope shape follows the same rule.
    const nestedOpen = { interaction: { ...rawOpen, id: 'ix-reopen-nested' } };
    replace({ interaction: { ...nestedOpen.interaction, status: 'cancelled' } });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled']);
    replace(nestedOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['open'],
      'a nested non-resumable cancelled occurrence reopens on the authoritative relist');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions).map((card) => card.id),
      ['ix-reopen-nested'], 'the reopened nested card returns to the pending stack');
  } finally {
    stopClientTimers(model);
  }
});

test('U2: owner-resolved, resumable and terminal cancellations refuse stale open resurrection', () => {
  const model = pendingModelFixture();
  try {
    const replace = (raw) => model.replacePendingDecisions(
      [raw], model.selected, model.target(), model.connectionGeneration(), model.scope(), 1
    );
    const base = {
      id: 'ix-settled', kind: 'permission', machine_id: 'machine-one', session_id: 'chat-one',
      created_at: '2026-12-01T00:00:00Z', tool_name: 'Bash',
    };
    const open = { ...base };

    // An owner-resolved cancellation recorded in the snapshot never reopens.
    replace({ ...base, status: 'cancelled', resolution: { cancel: true } });
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled']);
    replace(open);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a cancelled occurrence with a recorded resolution stays settled');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), []);

    // A resumable cancellation never reopens from a stale open snapshot with the same payload.
    const resumableOpen = { ...base, resumable: true };
    replace({ ...resumableOpen, status: 'cancelled' });
    replace(resumableOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a resumable cancelled occurrence stays settled');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), []);

    // The nested envelope shape refuses resumable cancellations too.
    const nestedResumableOpen = { interaction: { ...base, resumable: true } };
    replace({ interaction: { ...nestedResumableOpen.interaction, status: 'cancelled' } });
    replace(nestedResumableOpen);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a nested resumable cancelled occurrence stays settled');

    // A decision carrying a local resolution object never reopens.
    replace(open);
    model.pendingDecisions[0].status = 'cancelled';
    model.pendingDecisions[0].resolution = { cancel: true };
    replace(open);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a locally recorded resolution keeps the cancellation settled');
    model.pendingDecisions[0].resolution = undefined;

    // Every other terminal status refuses the stale open snapshot.
    for (const settled of ['resolved', 'closed', 'dismissed', 'expired', 'ended', 'pending']) {
      replace({ ...base, status: settled });
      replace(open);
      assert.deepEqual(model.pendingDecisions.map((card) => card.status), [settled],
        'a ' + settled + ' card refuses the stale open snapshot');
    }

    // A local cancellation (status set locally while the raw snapshot stays open) never reopens.
    replace(open);
    model.pendingDecisions[0].status = 'cancelled';
    replace(open);
    assert.deepEqual(model.pendingDecisions.map((card) => card.status), ['cancelled'],
      'a local cancellation never reopens from a stale open snapshot');
    assert.deepEqual(InteractionDecision.agentPendingCards(model.pendingDecisions), []);
  } finally {
    stopClientTimers(model);
  }
});

// ---------------------------------------------------------------------------
// U3: Owner-visible text, refusals and supervision markers
// ---------------------------------------------------------------------------

const supervisionInputItem = {
  id: 'opening#0', seq: 1, role: 'user', kind: 'text',
  text: '<persona-supervision level="triage" />',
  source: { kind: 'supervision', conversation_id: 'direction-test' },
  injected: { kind: 'system', state: 'supervise', level: 'triage' },
};
const silentFinish = {
  id: 'finish#0', seq: 2, role: 'assistant', kind: 'tool_use',
  tool_use_id: 'finish', tool_name: 'mcp__persona__supervision_finish',
  tool_input: { visibility: 'silent' },
};
const silentReceipt = {
  id: 'receipt#0', seq: 3, role: 'user', kind: 'tool_result',
  tool_use_id: 'finish', text: JSON.stringify({ visibility: 'silent' }),
};
const INTERRUPTED_TEXTS = [
  ['en', 'Interrupted'],
  ['zh-Hans', '\u5df2\u4e2d\u65ad'],
  ['ja', '\u4e2d\u65ad\u3057\u307e\u3057\u305f'],
];

test('U3: owner replies stay visible and policy refusals never render as owner bubbles', () => {
  const owner = {
    id: 'u#0', seq: 1, role: 'user', kind: 'text',
    text: 'Owner reply words', client_msg_id: 'owner-msg-1',
  };
  const reply = { id: 'a#0', seq: 4, role: 'assistant', kind: 'text', text: 'Handled the request.' };
  const projected = BackgroundActivity.splitBackgroundRounds([owner, reply, silentFinish, silentReceipt], false, true, true);
  assert.deepEqual(projected.rounds, [], 'the owner reply round is not folded into background activity');
  assert.deepEqual(projected.timeline.map((item) => item.id), ['u#0', 'a#0', 'finish#0', 'receipt#0']);
  assert.equal(UnifiedBackgroundFold.isRealUserBoundary(owner), true);

  const promotedOwner = { ...owner, supervision_user: true };
  const promoted = BackgroundActivity.splitBackgroundRounds([promotedOwner, silentFinish, silentReceipt, reply], false, true, true);
  assert.deepEqual(promoted.rounds, [], 'a supervision_user owner reply stays visible');
  assert.ok(promoted.timeline.some((item) => item.id === 'u#0'));
  assert.equal(UnifiedBackgroundFold.roundSignal([promotedOwner, silentFinish, silentReceipt]), 'owner');

  // Folding keeps a readable prefix and never swallows the whole owner message.
  assert.equal(BubbleFold.evaluateBubbleFold('Quick follow-up question.', 280, 1).foldable, false);
  const longOwner = Array.from({ length: 30 }, (_, index) => `Owner line ${index + 1}`).join('\n');
  const folded = BubbleFold.evaluateBubbleFold(longOwner, 280, 1);
  assert.equal(folded.foldable, true);
  assert.ok(folded.foldedText.length > 0);
  assert.ok(folded.foldedText.endsWith('\u2026'));
  assert.ok(folded.foldedText.split('\n').length <= BubbleFold.bubbleFoldSpec(1).shown);

  // A structured policy refusal is an event row, never a user bubble, and keeps its public refusal text.
  const rawRefusal = {
    id: 'refusal#0', seq: 2, role: 'system', kind: 'notice',
    text: '{"type":"system","secret":"raw-record"}',
    model_refusal: { subtype: 'model_refusal', category: 'safety', text: 'The provider declined this request.' },
  };
  const rows = Domain.projectTranscriptRows([owner, rawRefusal], false, [], '', undefined, undefined, undefined, false);
  const userRows = rows.filter((row) => row.kind === 'input' || row.item?.role === 'user');
  assert.equal(userRows.length, 1);
  assert.equal(userRows[0].item.text, 'Owner reply words');
  assert.equal(userRows.some((row) => (row.item?.text || '').includes('declined')), false);
  const refusalRow = rows.find((row) => row.item?.model_refusal);
  assert.ok(refusalRow);
  assert.notEqual(refusalRow.kind, 'input');
  assert.equal(refusalRow.item.role, 'system');
  const refusalView = AgentEvents.agentEventDisplay({ ...rawRefusal, text: '' }, (key) => key);
  assert.equal(refusalView.label, 'ev_model_refusal');
  assert.equal(refusalView.tone, 'attention');
  assert.equal(refusalView.body, 'The provider declined this request.');
  assert.equal(UnifiedBackgroundFold.roundSignal([rawRefusal]), 'owner');
  assert.equal(WorkPresentation.workToolStatus({
    kind: 'tool', id: 'step-1',
    use: { id: 'u1', kind: 'tool_use', tool_name: 'Bash', tool_input: { command: 'ls' }, ts: '2026-12-16T01:00:00Z' },
    result: { id: 'r1', kind: 'tool_result', outcome: { status: 'interrupted' }, text: '' },
    failed: false, images: [],
  }, false), 'work_interrupted');
});

test('U3: cross-locale Interrupted notices stay fail-visible', () => {
  for (const [locale, text] of INTERRUPTED_TEXTS) {
    const notice = { id: 'notice-' + locale, seq: 2, role: 'system', kind: 'notice', text };
    assert.equal(UnifiedBackgroundFold.isTerminalFailVisibleNotice(notice), true, locale + ' Interrupted is terminal');
    assert.equal(UnifiedBackgroundFold.roundSignal([notice]), 'owner', locale + ' Interrupted stays visible');
    const group = UnifiedBackgroundFold.buildUnifiedBackgroundGroup([notice]);
    assert.equal(group.collapsed, false, locale + ' Interrupted never folds');
    assert.equal(group.reason, 'owner');
  }
  assert.equal(UnifiedBackgroundFold.isTerminalFailVisibleNotice(
    { id: 'retry', seq: 2, role: 'system', kind: 'notice', text: 'Request failed\uff08\u6b63\u5728\u91cd\u8bd5\uff09' }
  ), false, 'a retrying notice is not terminal');
});

test('U3: supervision activity reports cross-locale Interrupted notices as Stopped', () => {
  // SupervisionActivity.supervisionRun maps the hub's localized Interrupted transcript notice in en, zh-Hans
  // and ja to 'stopped' (supervision_activity_stopped, "Stopped") instead of 'done' ("Handled"). The same run
  // backs both projectTranscriptRows and BackgroundActivity.splitBackgroundRounds.
  for (const [locale, text] of INTERRUPTED_TEXTS) {
    const notice = { id: 'notice-' + locale, seq: 2, role: 'system', kind: 'notice', text };
    assert.equal(SupervisionActivity.supervisionRun([supervisionInputItem, notice], false).status, 'stopped',
      locale + ' Interrupted maps to Stopped');
    const rows = Domain.projectTranscriptRows([supervisionInputItem, notice], false, [], '', undefined, undefined, undefined, true);
    const activity = rows.find((row) => row.supervisionActivity)?.supervisionActivity;
    assert.equal(activity?.status, 'stopped', 'transcript row for ' + locale + ' reports Stopped');
    const split = BackgroundActivity.splitBackgroundRounds([supervisionInputItem, silentFinish, silentReceipt, notice], false, true, false);
    assert.equal(split.rounds.length, 1);
    assert.equal(split.rounds[0].supervisionActivity?.status, 'stopped', 'background round for ' + locale + ' reports Stopped');
  }
});

test('U3: the supervision fallback body strips internal persona-supervision markers', () => {
  // SupervisionActivity.supervisionBody strips leading persona-context envelopes and standalone
  // <persona-supervision ... /> lines, so SupervisionRoleActivity renders a marker-free fallback body
  // whenever parseSupervisionPrompt returns undefined.
  const raw = 'Owner words\n<persona-supervision level="info" />';
  assert.equal(SupervisionActivity.parseSupervisionPrompt(raw), undefined, 'the fallback path is taken');
  const body = SupervisionActivity.supervisionBody(raw);
  assert.equal(body, 'Owner words', 'the fallback body is marker-free');
  const wrapped = '<persona-context kind="message-source">{"kind":"supervision"}</persona-context>\n' + raw;
  const unwrapped = SupervisionActivity.supervisionBody(wrapped);
  assert.equal(unwrapped, 'Owner words', 'the context envelope and marker are both stripped');
  assert.equal(SupervisionActivity.supervisionBody('Owner words <persona-supervision level="info" />'),
    'Owner words <persona-supervision level="info" />', 'inline owner text is preserved');
  const activitySource = readFileSync(new URL('components/SupervisionRoleActivity.ets', ETS_ROOT), 'utf8');
  assert.match(activitySource, /supervisionBody\(this\.original \|\| this\.activity\.text\)/,
    'the card body renders supervisionBody on the fallback path');
});

// ---------------------------------------------------------------------------
// U4: History scroll, send and undo
// ---------------------------------------------------------------------------

test('U4: reading anchors keep the visible row while history prepends and paging stays bounded', () => {
  const anchor = ConversationReading.parseReadingAnchor(JSON.stringify({ id: 'read-message', offset: -18, atEnd: false }));
  assert.equal(anchor.offset, -18);
  assert.equal(anchor.atEnd, false);
  assert.equal(ConversationReading.readingAnchorIndex(['older', 'before', 'read-message', 'after', 'newest'], anchor), 2);
  assert.equal(ConversationReading.readingAnchorIndex(['recent'], anchor), -1, 'missing history is not turned into newest');
  for (const value of ['', '{}', 'null', '{"id":"a","offset":"3","atEnd":false}']) {
    assert.deepEqual(ConversationReading.parseReadingAnchor(value), { id: '', offset: 0, atEnd: true });
  }
  assert.equal(ConversationReading.parseReadingAnchor(JSON.stringify({ id: 'a', offset: 999999, atEnd: false })).offset, 100000);

  const heights = [60, 220, 60, 220, 60, 220, 60, 220];
  assert.deepEqual(ConversationReading.measuredReadingBoundary(2, 641, 600, 8, 8, (index) => heights[index]),
    { nextIndex: 7, fromBottom: 641 });
  assert.equal(ConversationReading.measuredReadingBoundary(-1, 500, 600, 8, 8, (index) => heights[index]), undefined);
  assert.equal(ConversationReading.measuredReadingBoundary(2, 500, 600, 8, 9, (index) => index === 4 ? 0 : heights[index]), undefined);

  const budget = new ConversationReading.AutoEarlierFillBudget();
  assert.deepEqual([0, 1, 2, 3].map(() => budget.allowAutoFill()), [true, true, true, true]);
  assert.equal(budget.allowAutoFill(), false, 'automatic backward paging stops at the cap');
  budget.observeUserScroll(-12);
  assert.equal(budget.allowAutoFill(), false, 'toward-top motion does not rearm the cap');
  budget.observeUserScroll(24);
  assert.equal(budget.allowAutoFill(), true, 'leaving the top rearms a fresh bounded burst');
  budget.rearmForGesture();
  assert.equal(budget.usedFills, 0);

  const memory = new ConversationReading.DirectionReadingMemory(4);
  for (let index = 0; index < 10; index++) {
    memory.set('key-' + index, { id: 'message-' + index, offset: -index, atEnd: false });
  }
  assert.equal(memory.size(), 4, 'saved reading positions stay bounded');
  assert.equal(memory.peek('key-0'), undefined);
  assert.deepEqual(memory.peek('key-9'), { id: 'message-9', offset: -9, atEnd: false });

  const shared = new ConversationReading.DirectionReadingMemory(4);
  shared.set('mem', { id: 'm1', offset: -5, atEnd: false, clearFloorSeq: 3 });
  const coordinator = new ConversationReading.DirectionReadingCoordinator(shared);
  const began = coordinator.begin('key-1', 'mem', false, 3, 'hist-1');
  assert.deepEqual(began.remembered, { id: 'm1', offset: -5, atEnd: false, clearFloorSeq: 3 });
  assert.deepEqual(coordinator.applyLoaded('key-1', '{}', began.remembered, 3, 'hist-1', began.hasMemory), {
    anchor: { id: 'm1', offset: -5, atEnd: false, clearFloorSeq: 3 },
    cancelled: false,
  });
  const changed = coordinator.begin('key-2', 'mem-2', false, 3, 'hist-1');
  shared.set('mem-2', { id: 'm9', offset: -9, atEnd: false, clearFloorSeq: 3 });
  assert.deepEqual(coordinator.applyLoaded('key-2', '{}', changed.remembered, 3, 'hist-2', changed.hasMemory), {
    anchor: { id: '', offset: 0, atEnd: true },
    cancelled: true,
  });
  assert.equal(ConversationReading.readingSizeClassChanges(1, 28 / 17), true);
  assert.equal(ConversationReading.readingSizeClassChanges(1, 23 / 17), false);
});

test('U4: optimistic sends reconcile one-to-one with authoritative echoes without duplicate bubbles', async () => {
  const feedback = new ChatSendFeedbackModule.ChatSendFeedback('local-1', 'machine', 'session', 10, 1000, 'idle', '', '');
  assert.equal(feedback.visible(1000), 'sending');
  feedback.accept(1100);
  assert.equal(feedback.visible(1100), 'processing');
  assert.equal(feedback.visible(1100 + ChatSendFeedbackModule.ChatSendFeedback.acceptedWindow), '');
  feedback.observeItems([{ id: 'old', seq: 9, role: 'user', kind: 'text', client_msg_id: 'local-1' }]);
  assert.equal(feedback.echoSequence, -1, 'an earlier user item is not this send echo');
  feedback.observeItems([{ id: 'echo', seq: 11, role: 'user', kind: 'text', client_msg_id: 'LOCAL-1' }]);
  assert.equal(feedback.echoSequence, 11, 'the echo matches case-insensitively once');
  feedback.observeItems([{ id: 'echo-again', seq: 13, role: 'user', kind: 'text', client_msg_id: 'local-1' }]);
  assert.equal(feedback.echoSequence, 11, 'a duplicate echo does not move the settled echo');
  feedback.observeItems([{ id: 'answer', seq: 12, role: 'assistant', kind: 'text', text: 'Done' }]);
  assert.equal(feedback.visible(1200), '', 'the answer finishes the send feedback');

  const model = pendingModelFixture();
  try {
    const target = model.target();
    model.localMessages = [
      { id: 'local-1', target, text: 'Continue', at: 1, state: 'pending', imageCount: 0 },
      { id: 'local-2', target, text: 'Continue', at: 2, state: 'pending', imageCount: 0 },
    ];
    const delivered = [];
    model.completeLocalDelivery = async (entry) => { delivered.push(entry.id); };
    model.publishTranscript([
      { id: 'echo-2', seq: 1, role: 'user', kind: 'text', text: 'Continue', client_msg_id: 'local-2' },
    ], false);
    await flush();
    assert.deepEqual(delivered, ['local-2'], 'the echo settles exactly one local bubble');
    assert.deepEqual(model.localMessages.map((entry) => entry.id), ['local-1']);
    assert.deepEqual(model.messages.map((message) => message.id), ['echo-2', 'local:local-1']);

    model.publishTranscript([
      { id: 'echo-2', seq: 1, role: 'user', kind: 'text', text: 'Continue', client_msg_id: 'local-2' },
      { id: 'echo-1', seq: 2, role: 'user', kind: 'text', text: 'Continue', client_msg_id: 'local-1' },
    ], false);
    await flush();
    assert.deepEqual(delivered, ['local-2', 'local-1']);
    assert.deepEqual(model.localMessages, []);
    assert.deepEqual(model.messages.map((message) => message.id), ['echo-2', 'echo-1'],
      'each optimistic bubble is replaced by its own authoritative echo without duplicates');
  } finally {
    stopClientTimers(model);
  }
});

test('U4: a case-variant client_msg_id echo settles the optimistic entry without duplicates', async () => {
  // ClientModel.reconcileMessageCopies matches echoed client_msg_id case-insensitively, like the
  // echoedMessageIdsLower() set used by publishMessages. A UUID client_msg_id echoed in another case settles
  // the visible bubble and calls durable delivery completion once; a later snapshot without client_msg_id
  // never reappears as a duplicate user bubble.
  const model = pendingModelFixture();
  try {
    const target = model.target();
    model.localMessages = [{ id: 'local-1', target, text: 'Continue', at: 1, state: 'pending', imageCount: 0 }];
    const delivered = [];
    model.completeLocalDelivery = async (entry) => { delivered.push(entry.id); };
    model.publishTranscript([
      { id: 'echo-1', seq: 1, role: 'user', kind: 'text', text: 'Continue', client_msg_id: 'LOCAL-1' },
    ], false);
    await flush();
    assert.deepEqual(model.messages.map((message) => message.id), ['echo-1']);
    assert.deepEqual(model.localMessages, [], 'the case-variant echo settles the local entry');
    assert.deepEqual(delivered, ['local-1'], 'durable delivery completion runs once');
    model.publishTranscript([
      { id: 'echo-1', seq: 1, role: 'user', kind: 'text', text: 'Continue' },
    ], false);
    await flush();
    assert.deepEqual(model.messages.map((message) => message.id), ['echo-1'],
      'the settled entry never reappears beside its echo');
    assert.deepEqual(model.localMessages, [], 'no local entry returns after a snapshot without client_msg_id');
    assert.deepEqual(delivered, ['local-1'], 'durable delivery completion still ran exactly once');
  } finally {
    stopClientTimers(model);
  }
});

async function archiveFixture(change) {
  const rows = ['main', 'background', 'inbox-item', 'lead'].map((id) => {
    const row = ResourceRow.from({ session_id: id, machine_id: 'studio', title: id }, 'conversation');
    row.group = 'group';
    row.manager = 'assistant';
    return row;
  });
  const calls = [];
  const client = {
    connected: true,
    demo: false,
    features: ['direction_sessions'],
    profile: { id: 'group', manager: 'assistant' },
    mainId: 'main',
    mainMachineId: 'studio',
    sidebarConfig: JSON.stringify({
      background_supervisor: 'background', leaders: ['lead'],
      conversation_pins_supported: true, pinned_conversations: [],
    }),
    conversations: rows,
    sessions: [],
    todos: [],
    scope: () => 'group/assistant',
    connectionGeneration: () => 1,
    owns: (generation, scope) => generation === 1 && scope === 'group/assistant',
    operationBlocked: () => false,
    refresh: async () => {},
    refreshAssistantSettings: async () => ({}),
    repo: () => ({
      call: async (path, method = 'GET', body = {}, _token, admit) => {
        if (method === 'GET') return { directions: [{ id: 'lead', name: 'Design' }, { id: 'main', name: 'Main', secretary: true }] };
        if (admit && !admit()) throw new Error('request_updated');
        calls.push({ path, method, body });
        return change ? change(path, method, body) : { ok: true };
      },
    }),
  };
  const model = new AllChatActions();
  model.bind(client);
  await flush();
  return { model, client, calls, target: (index = 2) => new ChatActionTarget(client, rows[index]) };
}

test('U4: AutoConversationsSheet archives through AllChatActions and offers toast Undo', () => {
  const source = readFileSync(new URL('components/AutoConversationsSheet.ets', ETS_ROOT), 'utf8');
  assert.match(source, /const undoEntry = await this\.actions\.archive\(this\.targetOf\(row\)\)/,
    'archiveRow delegates to AllChatActions and captures the FilingUndo entry created by that archive');
  assert.match(source, /toastCenter\.success\(tr\('phone_chat_archived'\), tr\('phone_chat_undo'\), undoAction\)/,
    'archive success toast offers the Undo action');
  assert.match(source, /this\.actions\.undoEntry\(undoEntry\)/,
    'the Undo action is bound to the captured FilingUndo entry');
  assert.doesNotMatch(source, /this\.actions\.undoMove\(\)/,
    'the toast Undo never calls the shared undoMove that could act on a newer entry');
  assert.match(source, /@Monitor\('actions\.undo'\)/,
    'a newer write clearing actions.undo invalidates the stale archive toast');
  assert.match(source, /toastCenter\.dismissAction\(action\)/,
    'the stale archive toast is dismissed by exact action identity');
  assert.doesNotMatch(source, /owner\.repo\(\)\.call\(/,
    'archiveRow no longer bypasses AllChatActions with a direct repository call');
  assert.doesNotMatch(source, /setConversationArchived/,
    'optimistic archive state is owned by AllChatActions');
});

test('U4: archiving a conversation offers Undo that unarchives and restores it', async () => {
  // AllChatActions.archive assigns a FilingUndo action after a successful archive; undoMove() posts
  // /api/v1/assistant/conversations/<id>/unarchive, restores the archived row and clears the action.
  const fixture = await archiveFixture();
  await fixture.model.archive(fixture.target());
  assert.equal(fixture.model.notice, 'phone_chat_archived');
  assert.ok(fixture.model.undo, 'archiving offers an Undo action');
  assert.deepEqual(fixture.calls.map((call) => call.path), ['/api/v1/assistant/conversations/inbox-item/archive']);
  assert.equal(fixture.client.conversations.some((row) => row.id === 'inbox-item'), false, 'the archived row leaves the active list');

  await fixture.model.undoMove();
  assert.deepEqual(fixture.calls.map((call) => [call.method, call.path]), [
    ['POST', '/api/v1/assistant/conversations/inbox-item/archive'],
    ['POST', '/api/v1/assistant/conversations/inbox-item/unarchive'],
  ]);
  assert.equal(fixture.model.notice, 'unarchived_toast');
  assert.equal(fixture.model.failure, false);
  assert.equal(fixture.model.undo, undefined, 'unarchiving is not itself reversible');
  const restored = fixture.client.conversations.find((row) => row.id === 'inbox-item');
  assert.ok(restored, 'the archived row returns to the active list');
  assert.equal(restored.machine, 'studio');
  assert.equal(restored.group, 'group');
  assert.equal(restored.manager, 'assistant');
});

test('U4: a failed unarchive undo fails closed without restoring the archived row', async () => {
  const fixture = await archiveFixture((path) => {
    if (path.endsWith('/unarchive')) throw Object.assign(new Error('offline'), { code: 'offline', status: 503 });
    return { ok: true };
  });
  await fixture.model.archive(fixture.target());
  assert.ok(fixture.model.undo, 'archiving offers an Undo action');
  await fixture.model.undoMove();
  assert.deepEqual(fixture.calls.map((call) => call.path), [
    '/api/v1/assistant/conversations/inbox-item/archive',
    '/api/v1/assistant/conversations/inbox-item/unarchive',
  ]);
  assert.equal(fixture.model.failure, true, 'the failed unarchive reports a failure');
  assert.equal(fixture.model.notice, 'offline');
  assert.equal(fixture.model.undo, undefined, 'a failed undo is not left actionable');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'inbox-item'), false,
    'the archived row stays out of the active list until unarchive succeeds');
});

test('U4: archive undo identity guards concurrent archives', async () => {
  let releaseUnarchive;
  const unarchiveGate = new Promise((resolve) => { releaseUnarchive = resolve; });
  const fixture = await archiveFixture((path) => {
    if (path.endsWith('/unarchive')) return unarchiveGate;
    return { ok: true };
  });
  await fixture.model.archive(fixture.target(2));
  const firstUndo = fixture.model.undo;
  assert.ok(firstUndo, 'the first archive offers Undo');
  const undoing = fixture.model.undoMove();
  await flush();
  assert.deepEqual(fixture.calls.map((call) => call.path), [
    '/api/v1/assistant/conversations/inbox-item/archive',
    '/api/v1/assistant/conversations/inbox-item/unarchive',
  ]);

  await fixture.model.archive(fixture.target(3));
  const secondUndo = fixture.model.undo;
  assert.ok(secondUndo && secondUndo !== firstUndo, 'the second archive installs a new Undo action');
  releaseUnarchive({ ok: true });
  assert.equal(await undoing, true, 'the first unarchive still completes');
  assert.equal(fixture.model.undo, secondUndo,
    'the old unarchive completion does not clear the newer archive Undo action');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'inbox-item'), true,
    'the first archived row is restored');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'lead'), false,
    'the second archived row remains archived');

  assert.equal(await fixture.model.undoMove(), true, 'the newer archive Undo remains actionable');
  assert.equal(fixture.model.undo, undefined, 'the newer unarchive clears its own Undo action');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'lead'), true,
    'the second archived row is restored by its own Undo');
});

test('U4: blocked or foreign archive undo clears the stale undo action', async () => {
  const blocked = await archiveFixture();
  await blocked.model.archive(blocked.target());
  assert.ok(blocked.model.undo, 'archiving offers Undo');
  blocked.client.operationBlocked = (path) => path.endsWith('/unarchive');
  assert.equal(await blocked.model.undoMove(), false, 'a blocked unarchive does not dispatch');
  assert.equal(blocked.model.undo, undefined, 'a blocked unarchive clears the stale Undo action');
  assert.equal(blocked.model.failure, true);
  assert.equal(blocked.model.notice, 'pending_action');
  assert.deepEqual(blocked.calls.map((call) => call.path), ['/api/v1/assistant/conversations/inbox-item/archive']);

  const foreign = await archiveFixture();
  await foreign.model.archive(foreign.target());
  assert.ok(foreign.model.undo, 'archiving offers Undo');
  foreign.client.owns = () => false;
  assert.equal(await foreign.model.undoMove(), false, 'a foreign target does not dispatch');
  assert.equal(foreign.model.undo, undefined, 'a foreign target clears the stale Undo action');
  assert.deepEqual(foreign.calls.map((call) => call.path), ['/api/v1/assistant/conversations/inbox-item/archive']);
});

test('U4: archive Undo stays bound to its captured entry and a newer write invalidates it', async () => {
  let releaseSecondArchive;
  const secondArchiveGate = new Promise((resolve) => { releaseSecondArchive = resolve; });
  const fixture = await archiveFixture((path) => {
    if (path.endsWith('/lead/archive')) return secondArchiveGate;
    return { ok: true };
  });
  const entryA = await fixture.model.archive(fixture.target(2));
  assert.ok(entryA, 'archive returns the FilingUndo entry it created');
  assert.equal(fixture.model.undo, entryA);
  assert.equal(fixture.model.notice, 'phone_chat_archived');

  // A second archive starts and synchronously clears the notice and undo entry while its write is in flight.
  const secondArchive = fixture.model.archive(fixture.target(3));
  await flush();
  assert.equal(fixture.model.undo, undefined, 'a newer write clears the previous undo entry');
  assert.equal(fixture.model.notice, '', 'a newer write clears the previous notice');
  const staleOutcome = await fixture.model.undoEntry(entryA);
  assert.equal(staleOutcome.succeeded, false, 'the invalidated entry cannot dispatch');
  assert.equal(staleOutcome.current, false, 'the invalidated entry must not drive a completion toast');
  assert.deepEqual(fixture.calls.filter((call) => call.path.endsWith('/unarchive')), [],
    'tapping the invalidated Undo dispatches no unarchive request');

  releaseSecondArchive({ ok: true });
  const entryB = await secondArchive;
  assert.ok(entryB && entryB !== entryA, 'the newer archive creates its own Undo entry');
  assert.equal(fixture.model.undo, entryB);
  assert.equal(fixture.model.notice, 'phone_chat_archived');

  const mismatched = await fixture.model.undoEntry(entryA);
  assert.equal(mismatched.succeeded, false, 'an old entry can never act on the newer archive');
  assert.equal(mismatched.current, false);
  assert.deepEqual(fixture.calls.filter((call) => call.path.endsWith('/unarchive')), [],
    'the mismatched old entry dispatches nothing');
  assert.equal(fixture.model.undo, entryB, 'the newer undo entry stays actionable');

  const current = await fixture.model.undoEntry(entryB);
  assert.equal(current.succeeded, true, 'the captured current entry undoes its own archive');
  assert.equal(current.current, true, 'the current entry may show its completion toast');
  assert.equal(fixture.calls.at(-1).path, '/api/v1/assistant/conversations/lead/unarchive');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'lead'), true);
  assert.equal(fixture.model.undo, undefined);
  assert.equal(fixture.model.notice, 'unarchived_toast');
});

async function undoRaceFixture(change) {
  const rows = ['main', 'background', 'inbox-item', 'lead'].map((id) => {
    const row = ResourceRow.from({ session_id: id, machine_id: 'studio', title: id }, 'conversation');
    row.group = 'group';
    row.manager = 'assistant';
    return row;
  });
  const calls = [];
  const refreshes = [];
  const client = {
    connected: true,
    demo: false,
    features: ['direction_sessions'],
    profile: { id: 'group', manager: 'assistant' },
    mainId: 'main',
    mainMachineId: 'studio',
    sidebarConfig: JSON.stringify({
      background_supervisor: 'background',
      leaders: ['inbox-item'],
      conversation_pins_supported: true,
      pinned_conversations: [
        { conversation_id: 'inbox-item', machine_id: 'studio' },
        { conversation_id: 'lead', machine_id: 'studio' },
      ],
    }),
    conversations: rows,
    sessions: [],
    todos: [],
    scope: () => 'group/assistant',
    connectionGeneration: () => 1,
    owns: (generation, scope) => generation === 1 && scope === 'group/assistant',
    operationBlocked: () => false,
    refresh: async () => { refreshes.push(calls.length); },
    refreshAssistantSettings: async () => ({}),
    repo: () => ({
      call: async (path, method = 'GET', body = {}, _token, admit) => {
        if (method === 'GET') return { directions: [{ id: 'lead', name: 'Design' }, { id: 'main', name: 'Main', secretary: true }] };
        if (admit && !admit()) throw new Error('request_updated');
        calls.push({ path, method, body });
        return change ? change(path, method, body) : { ok: true };
      },
    }),
  };
  const model = new AllChatActions();
  model.bind(client);
  await flush();
  const sidebar = () => JSON.parse(client.sidebarConfig);
  const pinnedIds = () => (sidebar().pinned_conversations || []).map((entry) => entry.conversation_id || entry);
  return { model, client, calls, refreshes, sidebar, pinnedIds, target: (index) => new ChatActionTarget(client, rows[index]) };
}

test('U4: a stale unarchive acknowledgement never clobbers a newer archive or its Undo toast', async () => {
  let releaseUnarchive;
  const unarchiveGate = new Promise((resolve) => { releaseUnarchive = resolve; });
  const fixture = await undoRaceFixture((path) => {
    if (path.endsWith('/inbox-item/unarchive')) return unarchiveGate;
    return { ok: true };
  });
  const entryA = await fixture.model.archive(fixture.target(2));
  assert.ok(entryA);
  assert.deepEqual(fixture.pinnedIds(), ['lead'], 'archiving A removes only A from the sidebar pins');
  assert.deepEqual(fixture.sidebar().leaders, [], 'archiving A removes A from the direction leaders');

  const undoing = fixture.model.undoEntry(entryA);
  await flush();
  // B archives successfully while A's unarchive is still in flight.
  const entryB = await fixture.model.archive(fixture.target(3));
  assert.ok(entryB && entryB !== entryA);
  assert.equal(fixture.model.notice, 'phone_chat_archived');
  assert.equal(fixture.model.undo, entryB);
  assert.deepEqual(fixture.pinnedIds(), [], 'archiving B removes B from the sidebar pins');

  const beforeRefreshes = fixture.refreshes.length;
  releaseUnarchive({ ok: true });
  const outcome = await undoing;
  assert.equal(outcome.succeeded, true, 'the stale unarchive still completes');
  assert.equal(outcome.current, false, 'a stale ack must not show its completion toast over a newer Undo toast');
  assert.equal(fixture.model.notice, 'phone_chat_archived',
    'the stale ack never sets unarchived_toast next to the newer archive Undo');
  assert.equal(fixture.model.undo, entryB, 'the stale ack never clears or replaces the newer archive Undo');
  assert.equal(fixture.model.failure, false);
  assert.deepEqual(fixture.pinnedIds(), ['inbox-item'],
    'the stale ack restores only A and never resurrects the newer archive B removal');
  assert.deepEqual(fixture.sidebar().leaders, ['inbox-item'],
    'the stale ack restores only A leader membership without disturbing other leaders');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'inbox-item'), true,
    'the unarchived row returns to the active list');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'lead'), false,
    'the newer archived row stays archived');
  assert.ok(fixture.refreshes.length > beforeRefreshes,
    'a stale ack still asks the hub to reconcile authoritative state');

  const newer = await fixture.model.undoEntry(entryB);
  assert.equal(newer.succeeded, true, 'the newer archive Undo remains actionable');
  assert.equal(newer.current, true);
  assert.equal(fixture.model.notice, 'unarchived_toast');
  assert.equal(fixture.model.undo, undefined);
  assert.deepEqual(fixture.pinnedIds().slice().sort(), ['inbox-item', 'lead']);
  assert.equal(fixture.client.conversations.some((row) => row.id === 'lead'), true);
});

test('U4: a stale unarchive failure never clobbers a newer archive notice or Undo action', async () => {
  let rejectUnarchive;
  const unarchiveGate = new Promise((_resolve, reject) => { rejectUnarchive = reject; });
  const fixture = await undoRaceFixture((path) => {
    if (path.endsWith('/inbox-item/unarchive')) return unarchiveGate;
    return { ok: true };
  });
  const entryA = await fixture.model.archive(fixture.target(2));
  const undoing = fixture.model.undoEntry(entryA);
  await flush();
  const entryB = await fixture.model.archive(fixture.target(3));
  assert.equal(fixture.model.notice, 'phone_chat_archived');
  assert.equal(fixture.model.undo, entryB);

  rejectUnarchive(Object.assign(new Error('offline'), { code: 'offline', status: 503 }));
  const outcome = await undoing;
  assert.equal(outcome.succeeded, false);
  assert.equal(outcome.current, false, 'a stale failure must not show its error toast over a newer Undo toast');
  assert.equal(fixture.model.notice, 'phone_chat_archived', 'the newer archive notice stays intact');
  assert.equal(fixture.model.failure, false, 'the newer archive state stays clean');
  assert.equal(fixture.model.undo, entryB, 'the newer archive Undo stays actionable');
  assert.deepEqual(fixture.pinnedIds(), [], 'the failed stale unarchive does not restore sidebar pins');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'inbox-item'), false,
    'the failed unarchive leaves its row archived');

  const newer = await fixture.model.undoEntry(entryB);
  assert.equal(newer.succeeded, true, 'the newer archive Undo still works after the stale failure');
  assert.equal(fixture.model.notice, 'unarchived_toast');
  assert.equal(fixture.client.conversations.some((row) => row.id === 'lead'), true);
});

test('U4: a stale unarchive acknowledgement preserves a newer pin mutation and its notice', async () => {
  let releaseUnarchive;
  const unarchiveGate = new Promise((resolve) => { releaseUnarchive = resolve; });
  const fixture = await undoRaceFixture((path) => {
    if (path.endsWith('/inbox-item/unarchive')) return unarchiveGate;
    return { ok: true };
  });
  const entryA = await fixture.model.archive(fixture.target(2));
  const undoing = fixture.model.undoEntry(entryA);
  await flush();
  assert.equal(await fixture.model.unpinConversation(fixture.target(3)), true,
    'a newer unpin succeeds while the unarchive is in flight');
  assert.equal(fixture.model.notice, 'phone_chat_unpinned_ordinary');
  assert.deepEqual(fixture.pinnedIds(), []);

  releaseUnarchive({ ok: true });
  const outcome = await undoing;
  assert.equal(outcome.succeeded, true);
  assert.equal(outcome.current, false);
  assert.equal(fixture.model.notice, 'phone_chat_unpinned_ordinary',
    'the stale ack does not replace the newer pin notice');
  assert.equal(fixture.model.undo, undefined, 'the pin owns the notice state');
  assert.deepEqual(fixture.pinnedIds(), ['inbox-item'],
    'the stale ack restores only A and preserves the newer unpin of B');
  assert.deepEqual(fixture.sidebar().leaders, ['inbox-item']);
});

// ---------------------------------------------------------------------------
// U5: Streaming Markdown and cards
// ---------------------------------------------------------------------------

test('U5: shared Markdown single-tilde and stream-chunk fixtures hold and unclosed fences degrade safely', () => {
  const markdownFixture = readJson(new URL('../../spec/fixtures/markdown/strikethrough.json', import.meta.url));
  assert.ok(markdownFixture.cases.length >= 14);
  const literalCases = markdownFixture.cases.filter((item) => item.expected.struck.length === 0);
  assert.ok(literalCases.length >= 11);
  for (const item of literalCases) {
    const blocks = Markdown.parseMarkdown(item.input.markdown);
    assert.equal(Markdown.markdownVisibleText(blocks), item.expected.text, item.name + ' visible text');
    const strikethrough = blocks.flatMap((block) => block.inlines || []).filter((node) => node.kind === 'strikethrough');
    assert.equal(strikethrough.length, 0, item.name + ' keeps single tildes literal');
  }
  // Harmony documents a non-strikethrough baseline; the three double-tilde cases stay outside this assertion.
  const doubleTildeCases = markdownFixture.cases.filter((item) => item.expected.struck.length > 0);
  assert.ok(doubleTildeCases.length >= 3);

  const chunkFixture = readJson(new URL('../../spec/fixtures/stream-chunks/split.json', import.meta.url));
  assert.ok(chunkFixture.cases.length >= 21);
  for (const item of chunkFixture.cases) {
    assert.deepEqual(StreamMarkdown.splitStreamChunksRaw(item.input.text), item.expected, item.name);
  }

  const full = 'Latency moved from ~14~16 ms.\n\n```swift\nlet pair = ~1~2\n';
  const split = StreamMarkdown.splitStreamChunks(full);
  assert.deepEqual(split.done, ['Latency moved from ~14~16 ms.']);
  assert.equal(split.tail, '```swift\nlet pair = ~1~2\n');
  const repaired = StreamMarkdown.repairStreamingMarkdown(split.tail);
  assert.equal(repaired.end, 'code');
  assert.equal(repaired.repaired, '```swift\nlet pair = ~1~2\n```');
  const repairedBlocks = Markdown.parseMarkdown(repaired.repaired);
  assert.equal(Markdown.markdownVisibleText(repairedBlocks).includes('let pair = ~1~2'), true,
    'an unclosed fence keeps the code reply visible instead of swallowing it');
  const fullBlocks = Markdown.parseMarkdown(full);
  const fullVisible = Markdown.markdownVisibleText(fullBlocks);
  assert.ok(fullVisible.includes('~14~16'));
  assert.ok(fullVisible.includes('let pair = ~1~2'));
  assert.equal(fullBlocks[0].inlines.some((node) => node.kind === 'strikethrough'), false);

  // Finished chunks never change as the reply streams in, and every non-whitespace character survives.
  let lastDone = [];
  for (let length = 1; length <= full.length; length += 2) {
    const parts = StreamMarkdown.splitStreamChunks(full.slice(0, length));
    assert.deepEqual(parts.done.slice(0, lastDone.length), lastDone, 'finished chunks stay immutable');
    lastDone = parts.done;
  }
  const finalParts = StreamMarkdown.splitStreamChunks(full);
  const nonWhitespace = (text) => text.replace(/\s+/g, '');
  assert.equal(nonWhitespace(finalParts.done.join('') + finalParts.tail), nonWhitespace(full));
});

test('U5: card evaluation is bounded and falls back on malformed or oversized input', (t) => {
  // Keep valid default-budget expressions independent of host scheduling.
  t.mock.method(Date, 'now', () => 1_000);
  assert.equal(CardActions.declaredCardActions({ card_class: 'answer', actions: [{ key: 'skip' }] }).cardClass, 'answer');
  for (const malformed of [
    null,
    { card_class: 'future_class' },
    { card_class: 'answer', actions: [{ key: 'future_action' }] },
    { card_class: 'answer', actions: 'skip' },
    { card_class: 7 },
  ]) {
    assert.equal(CardActions.declaredCardActions(malformed), undefined, 'malformed card declaration falls back');
  }
  assert.deepEqual(
    CardActions.resolveAgentCardActions({ kind: 'question', card: { card_class: 'future_class' }, canCancel: true }),
    { skip: { disabled: false }, handBack: { disabled: false }, writeOther: { disabled: false }, isReadOnlyHeld: false },
    'an unknown card class falls back to the app actions instead of dropping controls'
  );
  const folded = CardActions.foldCardText(Array.from({ length: 500 }, (_, index) => 'line ' + index).join('\n'), { maxLines: 4 });
  assert.equal(folded.truncated, true);
  assert.equal(folded.totalLines, 500);
  assert.equal(folded.omittedLines, 496);
  assert.equal(folded.text.split('\n').length, 4);

  assert.equal(ViewExpr.resolveBindableString({ $expr: ['concat', 'a', 'b'] }, {}, 'fallback'), 'ab');
  assert.equal(ViewExpr.resolveBindableString({ $expr: ['future_op', 'a'] }, {}, 'fallback'), 'fallback');
  assert.equal(ViewExpr.resolveBindableString({ $expr: 'not-an-array' }, {}, 'fallback'), 'fallback');
  assert.equal(ViewExpr.resolveBindableString({ $expr: ['get', 'x', '__proto__'] }, { x: { a: 1 } }, 'fallback'), 'fallback');
  let deep = { $expr: ['add', 1] };
  for (let depth = 0; depth < 10; depth++) deep = { $expr: ['add', deep] };
  assert.equal(ViewExpr.validateExprNode(deep).ok, false);
  assert.equal(ViewExpr.resolveBindableNumber(deep, {}, 7), 7);
  const wide = {
    $expr: ['concat', ...Array.from({ length: 15 }, () => ({
      $expr: ['concat', ...Array.from({ length: 15 }, () => 'x')],
    }))],
  };
  assert.match(ViewExpr.validateExprNode(wide).error, /AST node count exceeds/);
  assert.equal(ViewExpr.resolveBindableString(wide, {}, 'fallback'), 'fallback');
  let clockCalls = 0;
  assert.equal(ViewExpr.resolveBindableString({ $expr: ['concat', 'a', 'b'] }, {}, 'fallback', {
    budgetMs: 0, nowMs: () => (clockCalls++ === 0 ? 0 : 2),
  }), 'fallback', 'an exhausted deterministic budget returns the fallback');
  assert.equal(ViewExpr.resolveBindableTone('future', {}, 'neutral'), 'neutral');
  assert.equal(ViewExpr.resolveBindableColor('rainbow', {}, 'gray'), 'gray');
  assert.equal(ViewExpr.resolveBindableBoolean({ $expr: ['future_op'] }, {}, false), false);
  assert.equal(ViewExpr.validateDataModel({ value: 'x'.repeat(2001) }).ok, false);
  assert.equal(ViewExpr.validateDataModel({ ['k'.repeat(129)]: 1 }).ok, false);

  assert.equal(AssistantHTMLCard.HTML_SANDBOX_VERIFIED, false, 'HTML card execution stays fail-closed on the host');
  assert.equal(AssistantHTMLCard.HTML_CARD_MAX_BUDGET, 2);
  assert.equal(AssistantHTMLCard.clampHTMLCardHeight(undefined), AssistantHTMLCard.HTML_CARD_DEFAULT_HEIGHT);
  assert.equal(AssistantHTMLCard.clampHTMLCardHeight(9999), AssistantHTMLCard.HTML_CARD_MAX_HEIGHT);
  assert.equal(AssistantHTMLCard.clampHTMLCardHeight(10), AssistantHTMLCard.HTML_CARD_MIN_HEIGHT);
  const nonce = '11111111-2222-4333-8444-555555555555';
  const allowHttps = (url) => url.startsWith('https://');
  assert.deepEqual(
    AssistantHTMLCard.parseHTMLCardBridgeMessage(JSON.stringify({ instance: nonce, kind: 'reply', text: '  Go  ' }), nonce, true, allowHttps),
    { kind: 'reply', text: 'Go', url: '' }
  );
  assert.deepEqual(
    AssistantHTMLCard.parseHTMLCardBridgeMessage(JSON.stringify({ instance: nonce, kind: 'open', url: 'https://example.com/release' }), nonce, true, allowHttps),
    { kind: 'open', text: '', url: 'https://example.com/release' }
  );
  assert.equal(AssistantHTMLCard.parseHTMLCardBridgeMessage('x'.repeat(40000), nonce, true, allowHttps), undefined);
  assert.equal(AssistantHTMLCard.parseHTMLCardBridgeMessage(JSON.stringify({ instance: 'wrong', kind: 'reply', text: 'Go' }), nonce, true, allowHttps), undefined);
  assert.equal(AssistantHTMLCard.parseHTMLCardBridgeMessage(JSON.stringify({ instance: nonce, kind: 'reply', text: 'a'.repeat(2001) }), nonce, true, allowHttps), undefined);
  assert.equal(AssistantHTMLCard.parseHTMLCardBridgeMessage(JSON.stringify({ instance: nonce, kind: 'open', url: 'http://insecure.test' }), nonce, true, allowHttps), undefined);
  const actions = new AssistantHTMLCard.HTMLCardActionState();
  const reply = { kind: 'reply', text: 'Option B', url: '' };
  assert.equal(actions.receive(reply, false), true);
  assert.equal(actions.receive({ kind: 'open', text: '', url: 'https://example.com/' }, false), false, 'concurrent confirmation is refused');
  actions.decline();
  assert.equal(actions.muted, true);
  assert.equal(actions.receive(reply, false), false);
  const budget = new AssistantHTMLCard.HTMLExecutionBudget(2);
  assert.equal(budget.acquire('a'), true);
  assert.equal(budget.acquire('b'), true);
  assert.equal(budget.acquire('c'), false, 'at most two HTML card pages evaluate at once');
  assert.equal(budget.release('a'), true);
  assert.equal(budget.acquire('c'), true);
});

// ---------------------------------------------------------------------------
// U6: Core UI governance
// ---------------------------------------------------------------------------

test('U6: optional Core placements stay default-hidden and unregistered or unknown entries never render', () => {
  const region = {
    id: 'core/conversation.header',
    entries: ['core/conversation.tasks', 'core/conversation.future', 'core/conversation.unregistered'],
    variants: ['standard'],
  };
  const tasks = 'core/conversation.tasks';
  const future = 'core/conversation.future';
  const foreign = 'core/conversation.unregistered';
  const accepted = [{
    scope: 'global', region_id: region.id,
    entries: [{ id: tasks, visibility: 'hidden', binding: { hosts: ['harmony'] } }],
  }];
  const recommendation = {
    digest: 'rec-1',
    baseline: [{
      scope: 'global', region_id: region.id,
      entries: [
        { id: tasks, visibility: 'more', binding: { hosts: ['harmony'] } },
        { id: future, visibility: 'more', binding: { hosts: ['harmony'] } },
        { id: foreign, visibility: 'pinned', binding: { hosts: ['harmony'] } },
      ],
    }],
  };
  const projection = UIPlacementProjection.projectUIPlacements(
    { owner: { kind: 'hub_public', hub_scope: 'hub', manager_id: 'm' }, revision: 'rev-1', baseline: accepted, overrides: [] },
    recommendation, region, 'compact'
  );
  assert.deepEqual(projection.entries.map((entry) => [entry.id, entry.visibility]), [[tasks, 'hidden']],
    'a new recommendation never activates an optional entry and an unregistered ID never renders');
  assert.equal(UIPlacementProjection.entryIn(projection, future), undefined);

  for (const [label, entries] of [
    ['unknown visibility', [{ id: future, visibility: 'future_visibility', binding: { hosts: ['harmony'] } }]],
    ['omitted visibility', [{ id: future, binding: { hosts: ['harmony'] } }]],
    ['foreign binding', [{ id: future, visibility: 'pinned', binding: { hosts: ['web'] } }]],
  ]) {
    const dropped = UIPlacementProjection.projectUIPlacements(
      { owner: { kind: 'hub_public', hub_scope: 'hub', manager_id: 'm' }, revision: 'rev-1', baseline: [{ scope: 'global', region_id: region.id, entries }], overrides: [] },
      { digest: 'rec-1', baseline: [{ scope: 'global', region_id: region.id, entries: [{ id: future, visibility: 'pinned', binding: { hosts: ['harmony'] } }] }] },
      region, 'compact'
    );
    assert.deepEqual(dropped.entries, [], label + ' is not rendered');
  }

  const slots = readJson(new URL('../../spec/ui-governance/slots.json', import.meta.url));
  const harmonySlots = slots.slots.filter((slot) => slot.client === 'harmony' || slot.client === 'harmonyos');
  assert.ok(harmonySlots.length >= 12);
  let bindingFiles = 0;
  for (const slot of harmonySlots) {
    for (const relative of Object.keys(slot.binding || {})) {
      bindingFiles++;
      assert.equal(existsSync(new URL(relative, REPO_ROOT)), true, 'registered Harmony slot binding exists: ' + relative);
    }
  }
  assert.ok(bindingFiles >= 41);
});

test('U6: governed background activity and secondary placements keep their default-hidden boundaries', () => {
  const REGION = 'core/message.process-blocks';
  const LEAF = 'core/message.background-activity';
  assert.equal(ConversationPlacements.BACKGROUND_ACTIVITY_PLACEMENT_ID, LEAF);
  assert.equal(ConversationPlacements.messageProcessBlocksRegion, REGION);
  assert.deepEqual(ConversationPlacements.messageProcessBlocks, [
    { id: LEAF, label: 'background_activity', defaultVisibility: 'hidden' },
  ]);
  assert.equal(ConversationPlacements.backgroundActivityPlacementVisibility(undefined, 'compact'), undefined);
  assert.equal(ConversationPlacements.backgroundActivityFolded(undefined, 'compact', undefined), true,
    'the product default folds background activity');
  assert.equal(ConversationPlacements.backgroundActivityFolded(undefined, 'compact', false), false,
    'an older Hub legacy value still applies when no managed leaf exists');

  const bucket = (visibility, options = {}) => [{
    scope: 'global', region_id: REGION,
    entries: [{
      id: LEAF, visibility,
      ...(options.withBinding === false ? {} : { binding: { hosts: ['harmony'] } }),
    }],
  }];
  const read = (visibility, options = {}) => {
    const baseline = bucket(visibility, options);
    return {
      layout: {
        owner: { kind: 'hub_public', hub_scope: 'example-hub', manager_id: 'carrier' },
        revision: 'rev-1', baseline, overrides: [],
      },
      recommendation: { digest: 'catalog-1', baseline },
    };
  };
  assert.equal(ConversationPlacements.backgroundActivityFolded(read('hidden'), 'compact', false), true);
  assert.equal(ConversationPlacements.backgroundActivityFolded(read('pinned'), 'compact', true), false);
  assert.equal(ConversationPlacements.backgroundActivityFolded(read('more'), 'compact', false), false);
  const foldPatch = ConversationPlacements.backgroundActivityFoldPatch(read('hidden'), 'compact', true);
  assert.ok(foldPatch);
  assert.deepEqual(foldPatch.operations.find((operation) => operation.op === 'set_visibility'), {
    op: 'set_visibility',
    target: { scope: 'harmony:compact', region_id: REGION, id: LEAF },
    visibility: 'hidden',
  });
  assert.equal(ConversationPlacements.backgroundActivityFoldPatch(read('hidden', { withBinding: false }), 'compact', true), undefined);

  const badge = 'core/navigation.conversation-row-direction-badge';
  assert.equal(SecondaryPlacements.secondaryPlacementLayout(undefined, 'compact', 'sidebarConversations').visibility.get(badge), 'hidden');
  assert.equal(SecondaryPlacements.showDirectionBadges(undefined, 'compact', true), false);

  // Before a Hub accepts a binding, the legacy native menu keeps its shipped fallback; once managed, an
  // optional action without an accepted visibility stays hidden by default.
  assert.equal(ConversationPlacements.conversationActionLayout(undefined, 'compact', 'messages').visibility.get('core/message.ask-on-side'), 'more');
  const footerRegion = {
    scope: 'global', region_id: 'core/message.footer',
    entries: [
      { id: 'core/message.ask-on-side', visibility: 'hidden', binding: { hosts: ['harmony'] } },
      { id: 'core/message.copy', visibility: 'more', binding: { hosts: ['harmony'] } },
    ],
  };
  const managedRead = {
    layout: { owner: { kind: 'hub_public', hub_scope: 'hub', manager_id: 'm' }, revision: 'rev-1', baseline: [footerRegion], overrides: [] },
    recommendation: { digest: 'd-1', baseline: [footerRegion] },
  };
  const managedLayout = ConversationPlacements.conversationActionLayout(managedRead, 'compact', 'messages');
  assert.equal(managedLayout.visibility.get('core/message.ask-on-side'), 'hidden');
  assert.equal(managedLayout.visibility.get('core/message.copy'), 'more');
});

// ---------------------------------------------------------------------------
// R4/R5: Deterministic bounded main-thread work
// ---------------------------------------------------------------------------

test('R4/R5: large chat and streaming work stays deterministic and bounded', () => {
  const paragraph = 'The change touched ~14~16 ms latency and 3~5 files.\n\n| key | value |\n| --- | --- |\n| a | 1 |\n';
  const paragraphs = 120;
  const reply = Array.from({ length: paragraphs }, () => paragraph).join('\n');
  const baseline = StreamMarkdown.splitStreamChunks(reply);
  assert.ok(baseline.done.length > 0);
  assert.ok(baseline.done.length <= paragraphs * 2 + 1, 'chunk count stays linear in the paragraph count');
  assert.ok(baseline.done.reduce((total, chunk) => total + chunk.length, 0) + baseline.tail.length <= reply.length,
    'one pass emits at most the input size');
  for (let run = 0; run < 5; run++) {
    const again = StreamMarkdown.splitStreamChunks(reply);
    assert.deepEqual(again, baseline, 'the split is deterministic');
  }
  const cache = new StreamMarkdown.IncrementalMarkdownCache();
  const first = cache.update(reply.slice(0, 5000));
  const parsesAfterFirst = cache.parseCount;
  const second = cache.update(reply.slice(0, 5001));
  assert.equal(cache.parseCount, parsesAfterFirst + 1, 'an appended character reparses only the active tail');
  assert.equal(second.length, first.length);
  assert.equal(second[0].block, first[0].block, 'finished chunks reuse their parsed block');
  assert.equal(cache.update(reply.slice(0, 5001)), second, 'an unchanged text performs no parse');
  assert.equal(cache.parseCount, parsesAfterFirst + 1);

  const manyParagraphs = Array.from({ length: 200 }, (_, index) => 'Paragraph ' + index + ' with ~14~16 ms range.').join('\n\n');
  assert.equal(Markdown.parseMarkdown(manyParagraphs).length, 200);
  const deepQuote = '>'.repeat(40) + ' deep';
  assert.equal(Markdown.parseMarkdown(deepQuote).length, 1, 'pathological nesting is bounded without throwing');

  const longOwner = Array.from({ length: 2000 }, (_, index) => 'Owner line ' + index).join('\n');
  const folded = BubbleFold.evaluateBubbleFold(longOwner, 280, 1);
  assert.equal(folded.foldable, true);
  assert.ok(folded.estimatedLines >= 2000);
  assert.ok(folded.foldedText.split('\n').length <= BubbleFold.bubbleFoldSpec(1).shown);
  assert.ok(folded.foldedText.length < 600, 'the folded prefix stays bounded');
  assert.deepEqual(BubbleFold.evaluateBubbleFold(longOwner, 280, 1), folded);

  let readingReads = 0;
  const rows = Array.from({ length: 2000 }, (_, index) => ({
    id: 'row-' + index,
    message: { id: 'display-' + index, itemId: 'item-' + index },
    get readingId() { readingReads++; return 'read-' + index; },
  }));
  const index = new ConversationTimeline.TimelinePositionIndex();
  const equivalent = rows.map((row) => ({ id: row.id, message: row.message }));
  for (let round = 0; round < 5; round++) {
    assert.equal(ConversationTimeline.reconcileTimelineRows(rows, equivalent, (old, next) => old.message === next.message), false);
    for (let position = 0; position < rows.length; position++) {
      assert.equal(index.get(rows, 0, 'message', 'display-' + position), position);
    }
  }
  assert.equal(readingReads, rows.length, 'the position index is built once for an unchanged timeline');

  assert.equal(ConversationTimeline.reconcileTimelineRows(rows, rows.slice().reverse(), (old, next) => old.message === next.message), true);
  assert.equal(rows.length, 2000);
  assert.equal(rows[0].id, 'row-1999');
  assert.equal(rows[1999].id, 'row-0');
});
