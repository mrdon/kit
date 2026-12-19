import { useCallback, useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { api, type Runner, type RunnerToken, type RunnersView } from '../api';
import { useSetChatContext } from '../chatContext';

// Sandbox runners: machines of the workspace's own that run agent code
// inside a sandbox. An admin makes a single-use token here, pastes the
// install command on the machine, and the runner shows up online. Revoking
// cuts it off at once.

const POLL_MS = 5000;

function relative(iso: string | null): string {
  if (!iso) return 'never';
  const mins = Math.floor((Date.now() - new Date(iso).getTime()) / 60000);
  if (mins < 1) return 'just now';
  if (mins < 60) return `${mins}m ago`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h ago`;
  return `${Math.floor(hours / 24)}d ago`;
}

function describe(r: Runner): string {
  switch (r.state) {
    case 'online':
      return `Online · ${r.sessions} of ${r.max_sessions} sessions in use`;
    case 'pending':
      return `Waiting to be installed · token ${r.token_expires_at && new Date(r.token_expires_at) > new Date() ? 'still valid' : 'expired'}`;
    case 'unknown':
      return `Kit could not check whether this runner is connected · last seen ${relative(r.last_seen_at)}`;
    default:
      return `Offline · last seen ${relative(r.last_seen_at)}`;
  }
}

function CopyButton({ text }: { text: string }) {
  const [copied, setCopied] = useState(false);
  const copy = () =>
    navigator.clipboard?.writeText(text).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    });
  return (
    <button className="btn" type="button" onClick={copy}>
      {copied ? 'Copied' : 'Copy'}
    </button>
  );
}

export default function Runners() {
  useSetChatContext('the Sandbox runners page (machines that run agent code)');
  const [view, setView] = useState<RunnersView | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [name, setName] = useState('');
  const [token, setToken] = useState<RunnerToken | null>(null);
  const [confirming, setConfirming] = useState<string | null>(null);

  const load = useCallback(() => {
    api
      .runners()
      .then(setView)
      .catch((e) => setErr((e as Error).message));
  }, []);

  useEffect(() => {
    load();
    const t = setInterval(load, POLL_MS);
    return () => clearInterval(t);
  }, [load]);

  const create = async () => {
    setBusy(true);
    setErr(null);
    try {
      setToken(await api.createRunnerToken({ name: name.trim() || undefined }));
      setName('');
      load();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  const revoke = async (r: Runner) => {
    setBusy(true);
    setErr(null);
    try {
      await api.revokeRunner(r.id);
      setConfirming(null);
      if (token?.name === r.name) setToken(null);
      load();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  const live = view?.runners.filter((r) => r.state !== 'revoked') ?? [];

  return (
    <div className="page">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <Link to="/admin">Admin</Link>
          <span className="crumb-sep">/</span>
          <span>Sandbox runners</span>
        </nav>
        <h1>Sandbox runners</h1>
        <p className="page-sub">
          A runner is a Linux machine of yours, such as an office mini PC, where agents run code and work on
          files. Everything runs in a sandbox with no network and no access to the rest of the machine. The
          runner connects out to Kit, so nothing has to be opened on your network.
        </p>
      </div>

      {err && <p className="banner banner-error">{err}</p>}
      {view && !view.enabled && (
        <p className="banner banner-error">
          Runners are switched off on this Kit: it has no Redis, which is where it keeps track of who is online.
        </p>
      )}

      <section className="panel">
        <h2 className="panel-title">Add a runner</h2>
        <form
          className="stack-form"
          onSubmit={(e) => {
            e.preventDefault();
            void create();
          }}
        >
          <label className="field">
            Name (optional)
            <input
              placeholder="office-mini"
              value={name}
              pattern="[a-z0-9][a-z0-9\-]*"
              title="Lower-case letters, digits and dashes"
              maxLength={40}
              onChange={(e) => setName(e.target.value)}
            />
          </label>
          <button className="btn" type="submit" disabled={busy || !view}>
            Make an install command
          </button>
        </form>
        {token && (
          <div className="card start-link">
            <div className="card-main">
              <div className="card-title">Install {token.name}</div>
              <p className="card-desc">
                Run this on the machine, within the hour. It installs the runner as a service and registers it
                here. The token in it works once and is shown only now. No sudo on that machine? Replace{' '}
                <code>sudo ./kit-runner install</code> with <code>./kit-runner install --user</code>.
              </p>
              <div className="pair-address-text">
                <code>{token.install_command}</code>
                <CopyButton text={token.install_command} />
              </div>
            </div>
          </div>
        )}
        {view && view.downloads.length > 0 ? (
          <p className="page-sub">
            Runner {view.version}, a single file:{' '}
            {view.downloads.map((d, i) => (
              <span key={d.arch}>
                {i > 0 ? ' · ' : ''}
                <a href={d.url} title={`sha256 ${d.sha256}`}>
                  Linux {d.arch}
                </a>
                {d.signed ? '' : ' (unsigned)'}
              </span>
            ))}
            {' · '}
            <a href={view.sums_url}>checksums</a>
          </p>
        ) : view ? (
          <p className="page-sub">This Kit was built without the runner binaries, so there is nothing to download yet.</p>
        ) : null}
      </section>

      <section className="panel">
        <h2 className="panel-title">Runners</h2>
        {view && live.length === 0 ? <p className="page-sub">No runners yet.</p> : null}
        <ul className="card-list">
          {live.map((r) => (
            <li key={r.id} className="card">
              <div className="card-main">
                <div className="card-title">{r.name}</div>
                <div className="chip-row">
                  <span className="chip">{r.state}</span>
                  {r.hostname && <span className="chip">{r.hostname}</span>}
                  {r.version && <span className="chip">{r.version}</span>}
                  {r.root_mode === 'host' && <span className="chip">development mode</span>}
                  {r.state === 'online' && r.limits !== 'systemd' && (
                    <span className="chip" title="It cannot limit a session's memory and CPU, so Kit only uses it in development mode. Run it as the installed service.">
                      {r.root_mode === 'host' ? 'no memory limits' : 'not used: no memory limits'}
                    </span>
                  )}
                </div>
                <p className="page-sub">{describe(r)}</p>
                <div className="page-head-actions">
                  {confirming === r.id ? (
                    <>
                      <button className="btn btn-danger" type="button" disabled={busy} onClick={() => void revoke(r)}>
                        Really revoke
                      </button>
                      <button className="btn" type="button" disabled={busy} onClick={() => setConfirming(null)}>
                        Keep
                      </button>
                    </>
                  ) : (
                    <button className="btn btn-danger" type="button" disabled={busy} onClick={() => setConfirming(r.id)}>
                      {r.state === 'pending' ? 'Cancel' : 'Revoke'}
                    </button>
                  )}
                </div>
              </div>
            </li>
          ))}
        </ul>
      </section>
    </div>
  );
}
