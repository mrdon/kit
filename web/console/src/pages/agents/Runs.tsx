import { useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { api, type AgentRun } from '../../api';
import { KEY_LABEL, STATUS_LABEL, duration, statusClass, tokens, usd, when } from './format';

interface Props {
  filter: { agent?: string; task?: string };
  empty: string;
  // Hide the agent column on an agent's own page.
  hideAgent?: boolean;
}

// RunsTable is run history: for one agent, one task, or (for someone who
// is not an admin) the runs about them.
export default function RunsTable({ filter, empty, hideAgent }: Props) {
  const [runs, setRuns] = useState<AgentRun[] | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [task, setTask] = useState(filter.task ?? '');

  useEffect(() => {
    setRuns(null);
    api
      .agentRuns({ agent: filter.agent, task: task || undefined })
      .then(setRuns)
      .catch((e) => setErr(e.message));
  }, [filter.agent, task]);

  if (err) return <div className="banner banner-error">{err}</div>;
  if (!runs) return <p className="muted">Loading runs…</p>;
  return (
    <>
      {task && (
        <p className="status-line">
          Runs on task <code>{task.slice(0, 8)}</code>.{' '}
          <button className="btn btn-ghost btn-sm" onClick={() => setTask('')}>
            Show all
          </button>
        </p>
      )}
      {runs.length === 0 ? (
        <p className="empty">{empty}</p>
      ) : (
        <div className="agent-table-wrap">
          <table className="agent-table">
            <thead>
              <tr>
                <th>Started</th>
                {!hideAgent && <th>Agent</th>}
                <th>Status</th>
                <th>Trigger</th>
                <th>About</th>
                <th className="num">Cost</th>
                <th className="num">Tokens</th>
                <th>Key</th>
                <th className="num">Took</th>
                <th>Summary</th>
              </tr>
            </thead>
            <tbody>
              {runs.map((r) => (
                <tr key={r.id}>
                  <td>
                    <Link to={`/admin/agents/runs/${r.id}`}>{when(r.created_at)}</Link>
                  </td>
                  {!hideAgent && <td>{r.agent_name}</td>}
                  <td>
                    <span className={statusClass(r.status)}>
                      {STATUS_LABEL[r.status] ?? r.status}
                    </span>
                  </td>
                  <td>
                    {r.trigger}
                    {r.task_id && !task && (
                      <button
                        className="agent-link"
                        title="Show the runs on this task"
                        onClick={() => setTask(r.task_id)}
                      >
                        all on this task
                      </button>
                    )}
                  </td>
                  <td>{r.subject}</td>
                  <td className="num">{usd(r.cost_usd, 4)}</td>
                  <td className="num" title={tokenTitle(r)}>
                    {tokens(r.tokens_in + r.tokens_cache_read + r.tokens_cache_write)} in ·{' '}
                    {tokens(r.tokens_out)} out
                  </td>
                  <td>{KEY_LABEL[r.key_source] ?? r.key_source}</td>
                  <td className="num">{duration(r.duration_ms)}</td>
                  <td className="agent-summary-cell">
                    {r.summary_withheld ? (
                      <span className="muted">Withheld: about {r.subject}</span>
                    ) : (
                      r.summary || r.error
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

export function tokenTitle(r: AgentRun): string {
  return (
    `${r.tokens_in.toLocaleString()} input, ${r.tokens_out.toLocaleString()} output; ` +
    `cached input: ${r.tokens_cache_read.toLocaleString()} read, ` +
    `${r.tokens_cache_write.toLocaleString()} written`
  );
}
