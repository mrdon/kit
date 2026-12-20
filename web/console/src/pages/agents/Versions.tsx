import { useEffect, useState } from 'react';
import { api, type AgentVersion, type AgentVersionDetail } from '../../api';
import { when } from './format';

interface Props {
  agentId: string;
  // A version to open straight away (linked from a run).
  open?: number;
  onRestored: () => void;
}

const SOURCE: Record<string, string> = {
  kit: 'in Kit',
  mcp: 'over MCP',
  console: 'in the console',
  restore: 'restore',
  system: 'Kit',
};

// Versions is an agent's configuration history: every change with who made
// it and why, what exactly it changed, and a way to put an old one back.
export default function Versions({ agentId, open, onRestored }: Props) {
  const [versions, setVersions] = useState<AgentVersion[] | null>(null);
  const [detail, setDetail] = useState<AgentVersionDetail | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [notes, setNotes] = useState<string[] | null>(null);
  const [busy, setBusy] = useState(false);

  const load = () => api.agentVersions(agentId).then(setVersions).catch((e) => setErr(e.message));
  const show = (n: number) =>
    api.agentVersion(agentId, n).then(setDetail).catch((e) => setErr(e.message));

  useEffect(() => {
    void load();
    if (open) void show(open);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agentId, open]);

  const restore = async (n: number) => {
    const note = window.prompt(
      `Restore v${n}? The charter, model, limits, roles, tools and schedules go back to what they were. ` +
        'It does not switch the agent on or off, and a schedule it re-creates comes back paused.\n\nWhy (optional):',
      '',
    );
    if (note === null) return;
    setBusy(true);
    setErr(null);
    try {
      const res = await api.restoreAgentVersion(agentId, n, note);
      setNotes(res.version ? [`Restored as v${res.version}.`, ...res.notes] : ['Already matches; nothing changed.']);
      setDetail(null);
      await load();
      onRestored();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  if (!versions) return err ? <div className="banner banner-error">{err}</div> : <p className="muted">Loading history…</p>;
  const latest = versions[0]?.version;
  return (
    <section className="panel">
      {err && <div className="banner banner-error">{err}</div>}
      {notes && (
        <div className="banner banner-ok" onClick={() => setNotes(null)}>
          {notes.map((n) => (
            <div key={n}>{n}</div>
          ))}
        </div>
      )}
      {versions.length === 0 && <p className="empty">No history yet.</p>}
      <ol className="agent-versions">
        {versions.map((v) => (
          <li key={v.version} className={detail?.version === v.version ? 'agent-version-open' : ''}>
            <button className="agent-version-head" onClick={() => void show(v.version)}>
              <span className="agent-version-n">v{v.version}</span>
              <span className="agent-version-what">{v.summary}</span>
              <span className="muted">
                {when(v.at)}
                {v.by && ` · ${v.by}`}
                {v.source && ` · ${SOURCE[v.source] ?? v.source}`}
              </span>
            </button>
            {v.note && <p className="agent-version-note">“{v.note}”</p>}
            {detail?.version === v.version && (
              <div className="agent-version-body">
                {detail.changes.length === 0 && (
                  <p className="muted">
                    {v.version === 1 ? 'The first version on record.' : 'Nothing differs from the version before.'}
                  </p>
                )}
                {detail.changes.map((c) => (
                  <div key={c.field} className="agent-change">
                    <div className="agent-change-label">{c.label}</div>
                    {c.lines && c.lines.length > 0 ? (
                      <pre className="agent-diff">
                        {c.lines.map((l, i) => (
                          <span key={i} className={l.op === '+' ? 'diff-add' : l.op === '-' ? 'diff-del' : ''}>
                            {l.op} {l.text}
                            {'\n'}
                          </span>
                        ))}
                      </pre>
                    ) : (
                      <div className="agent-change-values">
                        <span className="diff-del">{c.before || '(none)'}</span>
                        <span aria-hidden> → </span>
                        <span className="diff-add">{c.after || '(none)'}</span>
                      </div>
                    )}
                  </div>
                ))}
                {v.version !== latest && (
                  <div className="drawer-actions">
                    <button className="btn btn-ghost" disabled={busy} onClick={() => void restore(v.version)}>
                      Restore v{v.version}
                    </button>
                  </div>
                )}
              </div>
            )}
          </li>
        ))}
      </ol>
    </section>
  );
}
