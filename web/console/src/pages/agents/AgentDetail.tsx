import { useCallback, useEffect, useState } from 'react';
import { Link, useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { api, type Agent, type AgentMeta, type ReviewProposal } from '../../api';
import { useSetChatContext } from '../../chatContext';
import AgentForm, { draftOf, toEdit, type AgentDraft } from './AgentForm';
import BuiltinSwitch from './BuiltinSwitch';
import Schedules from './Schedules';
import RunsTable from './Runs';
import Spend from './Spend';
import Versions from './Versions';
import Review from './Review';
import { usd } from './format';

const TABS = [
  ['setup', 'Setup'],
  ['schedules', 'Schedules'],
  ['runs', 'Runs'],
  ['spend', 'Spend'],
  ['history', 'History'],
  ['review', 'Review'],
] as const;

// applyProposal turns a review's proposal into a form draft. Nothing is
// saved: the admin reads the prefilled form and presses Save, or doesn't.
function applyProposal(d: AgentDraft, p: ReviewProposal): AgentDraft {
  const next = { ...d, note: `From Kit's review: ${p.title}`.slice(0, 500) };
  switch (p.field) {
    case 'charter_append':
      return { ...next, charter: `${d.charter.trimEnd()}\n\n${p.value}` };
    case 'max_turns_per_run':
    case 'max_runs_per_task':
    case 'daily_budget_usd':
    case 'model':
      return { ...next, [p.field]: p.value };
    case 'revoke_tool':
      return { ...next, tools: d.tools.filter((t) => t !== p.value) };
    default:
      return d;
  }
}

// AgentDetail is one agent: its setup form, schedules, runs, spend,
// configuration history and reviews.
export default function AgentDetail() {
  useSetChatContext('one agent in the admin Agents pages');
  const { id = '' } = useParams();
  const nav = useNavigate();
  const [params, setParams] = useSearchParams();
  const [agent, setAgent] = useState<Agent | null>(null);
  const [meta, setMeta] = useState<AgentMeta | null>(null);
  const [draft, setDraft] = useState<AgentDraft | null>(null);
  const [prefilled, setPrefilled] = useState<string | null>(null);
  // A proposal opened from a review: shown in full above the form, and put
  // into the form only when the admin presses "Apply this change".
  const [pending, setPending] = useState<ReviewProposal | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [saved, setSaved] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const reviewId = params.get('review') ?? undefined;
  const tab = params.get('tab') ?? (reviewId ? 'review' : 'setup');
  const setTab = (t: string) => {
    setSaved(null);
    setParams(t === 'setup' ? {} : { tab: t });
  };

  const load = useCallback(
    () =>
      api
        .agent(id)
        .then((a) => {
          setAgent(a);
          return a;
        })
        .catch((e) => {
          setErr(e.message);
          return null;
        }),
    [id],
  );

  useEffect(() => {
    void load().then((a) => a && setDraft(draftOf(a)));
    api.agentsMeta().then(setMeta).catch((e) => setErr(e.message));
  }, [load]);

  const save = async (body: Parameters<typeof api.updateAgent>[1], done: string) => {
    setBusy(true);
    setErr(null);
    setSaved(null);
    try {
      const a = await api.updateAgent(id, body);
      setAgent(a);
      setDraft(draftOf(a));
      setPrefilled(null);
      setPending(null);
      setSaved(done);
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const saveForm = () => {
    const body = toEdit(draft!);
    if (typeof body === 'string') return setErr(body);
    void save(body, 'Saved.');
  };
  const remove = async () => {
    if (!agent || !window.confirm(`Delete ${agent.name}? It stops taking work; what it wrote is kept.`)) return;
    try {
      await api.deleteAgent(id);
      nav('/admin/agents');
    } catch (e) {
      setErr((e as Error).message);
    }
  };
  const openProposal = (p: ReviewProposal) => {
    if (!agent) return;
    setPending(p);
    setSaved(null);
    setTab('setup');
  };
  const applyPending = () => {
    if (!agent || !pending) return;
    setDraft(applyProposal(draftOf(agent), pending));
    setPrefilled(pending.title);
    setPending(null);
  };

  const dirty = agent && draft && JSON.stringify(draft) !== JSON.stringify(draftOf(agent));

  return (
    <div className="page">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <Link to="/admin">Admin</Link>
          <span className="crumb-sep">/</span>
          <Link to="/admin/agents">Agents</Link>
          <span className="crumb-sep">/</span>
          <span>{agent?.name ?? '…'}</span>
        </nav>
        {agent && (
          <div className="page-head-row agent-head">
            <h1>{agent.name}</h1>
            <div className="page-head-actions">
              <span className="agent-spend-today">
                {usd(agent.spent_today_usd)} of {usd(agent.daily_budget_usd)} today
                {agent.version > 0 && ` · v${agent.version}`}
              </span>
              <span className={agent.enabled ? 'pill pill-ok' : 'pill pill-off'}>
                {agent.enabled ? 'Enabled' : 'Disabled'}
              </span>
              <button
                className="btn btn-ghost"
                disabled={busy}
                onClick={() =>
                  void save({ enabled: !agent.enabled }, agent.enabled ? 'Disabled.' : 'Enabled.')
                }
              >
                {agent.enabled ? 'Disable' : 'Enable'}
              </button>
            </div>
          </div>
        )}
      </div>
      {err && <div className="banner banner-error">{err}</div>}
      {saved && (
        <div className="banner banner-ok" onClick={() => setSaved(null)}>
          {saved}
        </div>
      )}
      {agent && (
        <>
          {agent.builtin && (
            <BuiltinSwitch agent={agent} onChanged={() => void load()} onError={setErr} />
          )}
          <div className="agent-tabs" role="tablist">
            {TABS.map(([key, label]) => (
              <button
                key={key}
                role="tab"
                aria-selected={tab === key}
                className={tab === key ? 'agent-tab agent-tab-on' : 'agent-tab'}
                onClick={() => setTab(key)}
              >
                {label}
              </button>
            ))}
          </div>

          {tab === 'setup' && meta && draft && (
            <section className="panel">
              {pending && (
                <div className="banner agent-proposed" role="group" aria-label="Proposed change">
                  <div className="agent-proposed-head">
                    Proposed change to {pending.field}: <strong>{pending.title}</strong>
                  </div>
                  <pre className="agent-proposed-text">{pending.value}</pre>
                  <p className="field-note">
                    Nothing is in the form yet. Read the exact text above; it goes into the form
                    only when you apply it, and is saved only when you press Save.
                  </p>
                  <button className="btn btn-sm" onClick={applyPending}>
                    Apply this change
                  </button>{' '}
                  <button className="agent-link" onClick={() => setPending(null)}>
                    Discard
                  </button>
                </div>
              )}
              {prefilled && (
                <div className="banner agent-prefilled">
                  Prefilled from a proposal: <strong>{prefilled}</strong>. Nothing is saved until
                  you press Save.{' '}
                  <button
                    className="agent-link"
                    onClick={() => {
                      setDraft(draftOf(agent));
                      setPrefilled(null);
                    }}
                  >
                    Discard
                  </button>
                </div>
              )}
              <AgentForm meta={meta} draft={draft} onChange={setDraft} editing />
              <div className="drawer-actions">
                <button className="btn" disabled={busy || !dirty} onClick={saveForm}>
                  Save
                </button>
                <button className="btn btn-danger btn-spaced" onClick={() => void remove()}>
                  Delete agent
                </button>
              </div>
            </section>
          )}
          {tab === 'schedules' && meta && (
            <Schedules agent={agent} meta={meta} onChanged={() => void load()} />
          )}
          {tab === 'runs' && (
            <RunsTable
              filter={{ agent: agent.id, task: params.get('task') ?? undefined }}
              empty="This agent has not run yet."
              hideAgent
            />
          )}
          {tab === 'spend' && <Spend agentId={agent.id} />}
          {tab === 'history' && (
            <Versions
              agentId={agent.id}
              open={Number(params.get('version')) || undefined}
              onRestored={() => void load().then((a) => a && setDraft(draftOf(a)))}
            />
          )}
          {tab === 'review' && (
            <Review
              agentId={agent.id}
              reviewId={reviewId}
              proposal={params.has('proposal') ? Number(params.get('proposal')) : undefined}
              onOpen={openProposal}
            />
          )}
        </>
      )}
    </div>
  );
}
