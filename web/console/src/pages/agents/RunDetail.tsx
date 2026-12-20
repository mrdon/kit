import { useEffect, useState } from 'react';
import { Link, useParams } from 'react-router-dom';
import { api, type AgentRunDetail } from '../../api';
import { useMe } from '../../me';
import { useSetChatContext } from '../../chatContext';
import { KEY_LABEL, STATUS_LABEL, duration, statusClass, usd, when } from './format';
import { tokenTitle } from './Runs';

// One run. What comes back is already decided by the server: a run about
// one person shows its transcript and summary to that person only.
export default function RunDetail() {
  useSetChatContext('an agent run in the web console');
  const { id } = useParams();
  const me = useMe();
  const [run, setRun] = useState<AgentRunDetail | null>(null);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    if (id) api.agentRun(id).then(setRun).catch((e) => setErr(e.message));
  }, [id]);

  return (
    <div className="page">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <Link to="/admin/agents">{me?.is_admin ? 'Agents' : 'Agent runs about you'}</Link>
          {run && me?.is_admin && (
            <>
              <span className="crumb-sep">/</span>
              <Link to={`/admin/agents/${run.agent_id}?tab=runs`}>{run.agent_name}</Link>
            </>
          )}
          <span className="crumb-sep">/</span>
          <span>Run</span>
        </nav>
        <h1>Run{run ? ` by ${run.agent_name}` : ''}</h1>
      </div>
      {err && <div className="banner banner-error">{err}</div>}
      {run && (
        <>
          <section className="panel">
            <dl className="agent-facts">
              <dt>Status</dt>
              <dd>
                <span className={statusClass(run.status)}>
                  {STATUS_LABEL[run.status] ?? run.status}
                </span>
              </dd>
              <dt>Trigger</dt>
              <dd>{run.trigger}</dd>
              {run.subject && (
                <>
                  <dt>About</dt>
                  <dd>{run.about_me ? 'You' : run.subject}</dd>
                </>
              )}
              <dt>Started</dt>
              <dd>{when(run.started_at ?? run.created_at)}</dd>
              <dt>Took</dt>
              <dd>{duration(run.duration_ms) || 'not finished'}</dd>
              <dt>Cost</dt>
              <dd>{usd(run.cost_usd, 4)}</dd>
              <dt>Tokens</dt>
              <dd>{tokenTitle(run)}</dd>
              <dt>Model</dt>
              <dd>{run.model}</dd>
              <dt>Key</dt>
              <dd>
                {KEY_LABEL[run.key_source] ?? run.key_source}
                {run.key_suffix && ` (…${run.key_suffix})`}
              </dd>
              {run.version > 0 && me?.is_admin && (
                <>
                  <dt>Configuration</dt>
                  <dd>
                    <Link to={`/admin/agents/${run.agent_id}?tab=history&version=${run.version}`}>
                      v{run.version}
                    </Link>
                  </dd>
                </>
              )}
              {run.task_id && (
                <>
                  <dt>Task</dt>
                  <dd>
                    <Link to={`/tasks/${run.task_id}`}>Open the task</Link>
                  </dd>
                </>
              )}
            </dl>
            {run.error && <div className="banner banner-error">{run.error}</div>}
          </section>

          <section className="panel">
            <h2 className="panel-title">Summary</h2>
            {run.summary_withheld ? (
              <p className="muted">
                Withheld. This run was about {run.subject} and read their own data, so only they
                can read what it wrote.
              </p>
            ) : (
              <p className="agent-pre">{run.summary || 'None.'}</p>
            )}
          </section>

          {run.signals.length > 0 && (
            <section className="panel">
              <h2 className="panel-title">What it led to</h2>
              <ul className="agent-signal-list">
                {run.signals.map((s) => (
                  <li key={s.kind + s.at}>
                    {s.quantity > 1 ? `${s.quantity} ` : ''}
                    {s.label}
                    {s.detail && <span className="muted">: {s.detail}</span>}
                  </li>
                ))}
              </ul>
            </section>
          )}

          <section className="panel">
            <h2 className="panel-title">Transcript</h2>
            {run.transcript_withheld ? (
              <p className="muted">
                Withheld. Only {run.subject} can open the transcript of a run about them.
              </p>
            ) : run.transcript ? (
              <pre className="agent-transcript">{run.transcript}</pre>
            ) : (
              <p className="muted">
                None: the run made no model calls, or its transcript has been pruned (they are
                kept for seven days).
              </p>
            )}
          </section>
        </>
      )}
    </div>
  );
}
