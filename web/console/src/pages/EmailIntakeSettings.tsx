import { useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { api } from '../api';
import type { EmailTrigger, HandoffTarget } from '../api/core';
import { useSetChatContext } from '../chatContext';

// Per-user page: choose which agents may triage your new mail. Nothing reads
// your mailbox until you turn an agent on here.
export default function EmailIntakeSettings() {
  useSetChatContext('the Email intake settings page (agents that triage new mail)');
  const [loaded, setLoaded] = useState(false);
  const [hasMailbox, setHasMailbox] = useState(true);
  const [triggers, setTriggers] = useState<EmailTrigger[]>([]);
  const [handoff, setHandoff] = useState<string[]>([]);
  const [choices, setChoices] = useState<HandoffTarget[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    api
      .emailIntake()
      .then((r) => {
        setHasMailbox(r.has_mailbox);
        setTriggers(r.triggers ?? []);
        setHandoff((r.handoff_targets ?? []).map((t) => t.agent_user_id));
        setChoices(r.handoff_choices ?? []);
        setLoaded(true);
      })
      .catch((e) => setErr(e.message));
  }, []);

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setErr(null);
    setSaved(false);
    try {
      const r = await api.setEmailIntake({
        triggers: Object.fromEntries(
          triggers.map((t) => [t.binding_id, t.opted_in]),
        ),
        handoff_targets: handoff,
      });
      setTriggers(r.triggers ?? []);
      setHandoff((r.handoff_targets ?? []).map((t) => t.agent_user_id));
      setChoices(r.handoff_choices ?? []);
      setSaved(true);
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="page">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <Link to="/tasks">Tasks</Link>
          <span className="crumb-sep">/</span>
          <span>Email intake</span>
        </nav>
        <h1>Email intake</h1>
        <p className="page-sub">
          An agent your admin has set up can check your connected mailbox every
          15 minutes and turn follow-ups into tasks for you — skipping receipts
          and anything already tracked. It reads only new mail, and never sends
          or deletes anything.
        </p>
      </div>

      {err && <p className="banner banner-error">{err}</p>}
      {saved && <p className="banner banner-ok">Saved.</p>}

      {loaded && !hasMailbox && (
        <p className="banner banner-error" style={{ maxWidth: '32rem' }}>
          You haven’t connected a mailbox yet. Add an email integration under{' '}
          <Link to="/admin/integrations">Integrations</Link> first, then turn
          an agent on here.
        </p>
      )}

      {loaded && triggers.length === 0 && (
        <p className="page-sub">
          No agent is set up to triage mail yet. Ask an admin to bind the
          email.new_mail trigger to an agent.
        </p>
      )}

      {triggers.length > 0 && (
        <form onSubmit={save} className="stack-form" style={{ maxWidth: '32rem' }}>
          {triggers.map((t) => (
            <label className="switch" key={t.binding_id}>
              <input
                type="checkbox"
                checked={t.opted_in}
                disabled={!hasMailbox && !t.opted_in}
                onChange={(e) =>
                  setTriggers(
                    triggers.map((x) =>
                      x.binding_id === t.binding_id
                        ? { ...x, opted_in: e.target.checked }
                        : x,
                    ),
                  )
                }
              />
              <span className="switch-track" aria-hidden="true" />
              <span>Let {t.agent_name} triage my new mail</span>
            </label>
          ))}
          <h2>Routing your mail</h2>
          <p className="page-sub">
            You can tell your triage agent that some requests belong to another
            team (“Downtown Dialog requests go to Marketing”). It can hand a
            request only to an agent you allow here, and passes on just the
            details it pulled out, never the email. You can list only agents
            you could give a task to yourself.
          </p>
          {choices.length === 0 && (
            <p className="page-sub">No agent is available to route mail to.</p>
          )}
          {choices.map((c) => (
            <label className="switch" key={c.agent_user_id}>
              <input
                type="checkbox"
                checked={handoff.includes(c.agent_user_id)}
                onChange={(e) =>
                  setHandoff(
                    e.target.checked
                      ? [...handoff, c.agent_user_id]
                      : handoff.filter((x) => x !== c.agent_user_id),
                  )
                }
              />
              <span className="switch-track" aria-hidden="true" />
              <span>Allow mail to be routed to {c.name}</span>
            </label>
          ))}
          <div className="drawer-actions">
            <button className="btn" type="submit" disabled={busy}>
              {busy ? 'Saving…' : 'Save'}
            </button>
          </div>
        </form>
      )}
    </div>
  );
}
