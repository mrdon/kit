import { useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { api, type AgentReview, type AgentSignals, type ReviewProposal } from '../../api';
import { usd, when } from './format';

interface Props {
  agentId: string;
  // A specific stored review and proposal, from a link on a review card.
  reviewId?: string;
  proposal?: number;
  onOpen: (p: ReviewProposal) => void;
}

// Review shows what an agent's runs led to (signals) and the last review
// Kit wrote of it. A proposal is only a suggestion: "Open as an edit"
// prefills the setup form, and nothing changes until the admin saves it.
export default function Review({ agentId, reviewId, proposal, onOpen }: Props) {
  const [signals, setSignals] = useState<AgentSignals | null>(null);
  const [review, setReview] = useState<AgentReview | null | undefined>(undefined);
  const [days, setDays] = useState(7);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    api.agentSignals(agentId, days).then(setSignals).catch((e) => setErr(e.message));
  }, [agentId, days]);
  useEffect(() => {
    api.agentReview(agentId, reviewId).then(setReview).catch((e) => setErr(e.message));
  }, [agentId, reviewId]);

  const r = signals?.report;
  const counts = Object.entries(r?.signals ?? {}).sort((a, b) => b[1] - a[1]);
  return (
    <>
      {err && <div className="banner banner-error">{err}</div>}
      <section className="panel">
        <div className="page-head-row">
          <h2 className="panel-title">What its runs led to</h2>
          <label className="field agent-field-inline">
            <select value={days} onChange={(e) => setDays(Number(e.target.value))}>
              <option value={7}>Last 7 days</option>
              <option value={30}>Last 30 days</option>
              <option value={90}>Last 90 days</option>
            </select>
          </label>
        </div>
        {!r ? (
          <p className="muted">Loading…</p>
        ) : r.runs === 0 ? (
          <p className="empty">No runs in this window.</p>
        ) : (
          <>
            <p className="status-line">
              {r.runs} runs, {usd(r.cost_usd)}
              {signals?.rejection_rate !== undefined &&
                ` · ${Math.round(signals.rejection_rate * 100)}% of ${signals.answered} answered cards declined`}
              {r.subject_runs > 0 &&
                ` · ${r.subject_runs} were about one person and are counted only`}
            </p>
            <ul className="agent-signal-list">
              {counts.map(([kind, n]) => (
                <li key={kind} className={signals!.troubles.includes(kind) ? 'agent-trouble' : ''}>
                  <strong>{n}</strong> {signals!.labels[kind] ?? kind}
                </li>
              ))}
            </ul>
            {(r.by_version ?? []).length > 1 && (
              <table className="agent-table">
                <thead>
                  <tr>
                    <th>Configuration</th>
                    <th className="num">Runs</th>
                    <th className="num">Cost</th>
                    <th className="num">Troubles</th>
                  </tr>
                </thead>
                <tbody>
                  {r.by_version!.map((v) => (
                    <tr key={v.version}>
                      <td>{v.version === 0 ? 'Before history' : `v${v.version}`}</td>
                      <td className="num">{v.runs}</td>
                      <td className="num">{usd(v.cost_usd, 4)}</td>
                      <td className="num">{v.troubles}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            {(r.notes ?? []).length > 0 && (
              <>
                <h3 className="agent-subhead">Details</h3>
                <ul className="agent-notes">
                  {r.notes!.map((n, i) => (
                    <li key={i}>
                      <Link to={`/admin/agents/runs/${n.run_id}`}>{when(n.at)}</Link>{' '}
                      {signals!.labels[n.kind] ?? n.kind}: <q>{n.detail}</q>
                    </li>
                  ))}
                </ul>
              </>
            )}
          </>
        )}
      </section>

      <section className="panel">
        <h2 className="panel-title">Kit's last review</h2>
        {review === undefined ? (
          <p className="muted">Loading…</p>
        ) : review === null ? (
          <p className="empty">
            None yet. Kit reviews each active agent weekly once it has a few finished runs, and
            puts the review on a card for admins.
          </p>
        ) : (
          <>
            <p className="status-line">
              Written {when(review.created_at)}, covering {when(review.since)} to{' '}
              {when(review.until)}. A model wrote this from the counts above; check it against the
              runs. Nothing here has been applied.
            </p>
            {review.observations && <p className="agent-pre">{review.observations}</p>}
            {review.proposals.length === 0 && <p className="muted">No changes proposed.</p>}
            <ol className="agent-proposals">
              {review.proposals.map((p, i) => (
                <li key={i} className={proposal === i ? 'agent-proposal-picked' : ''}>
                  <strong>{p.title}</strong>
                  <p>{p.why}</p>
                  {p.field ? (
                    <>
                      <div className="agent-proposed">
                        <div className="agent-proposed-head">Proposed change to {p.field}:</div>
                        <pre className="agent-proposed-text">{p.value}</pre>
                      </div>
                      <button className="btn btn-ghost btn-sm" onClick={() => onOpen(p)}>
                        Open as an edit
                      </button>
                    </>
                  ) : (
                    <span className="field-note">Advice only: make this change by hand if you agree.</span>
                  )}
                </li>
              ))}
            </ol>
          </>
        )}
      </section>
    </>
  );
}
