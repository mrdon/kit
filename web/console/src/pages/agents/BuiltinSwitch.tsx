import { useState } from 'react';
import { api, type Agent } from '../../api';

interface Props {
  agent: Agent;
  onChanged: () => void;
  onError: (msg: string | null) => void;
}

// BuiltinSwitch is the on/off for a built-in agent's work (the Copywriter
// drafting promo copy, Inbox Triage reading mailboxes), with what the path
// it replaces is doing. Flipping it is the same operation as the tool an
// admin would otherwise type.
export default function BuiltinSwitch({ agent, onChanged, onError }: Props) {
  const b = agent.builtin!;
  const [role, setRole] = useState(agent.roles[0] ?? '');
  const [busy, setBusy] = useState(false);
  const [said, setSaid] = useState<string | null>(null);

  const flip = async () => {
    setBusy(true);
    onError(null);
    setSaid(null);
    try {
      const res = await api.switchBuiltin(agent.id, !b.on, role);
      // The owning app answers a request it won't carry out in words.
      if (res.moved) onChanged();
      else setSaid(res.message);
    } catch (e) {
      onError((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="panel agent-builtin">
      <div className="page-head-row">
        <div>
          <h2 className="panel-title">
            Built-in: {b.kind.replace('_', ' ')}{' '}
            <span className={b.on ? 'pill pill-ok' : 'pill pill-off'}>{b.on ? 'On' : 'Off'}</span>
          </h2>
          <p className="status-line">{b.summary}</p>
        </div>
        {b.can_switch && (
          <div className="page-head-actions">
            {b.needs_role && !b.on && (
              <label className="field agent-field-inline">
                Approved by
                <select value={role} onChange={(e) => setRole(e.target.value)}>
                  {agent.roles.length === 0 && <option value="">(give it a role first)</option>}
                  {agent.roles.map((r) => (
                    <option key={r} value={r}>
                      {r}
                    </option>
                  ))}
                </select>
              </label>
            )}
            <button
              className={b.on ? 'btn btn-ghost' : 'btn'}
              disabled={busy || (b.needs_role && !b.on && !role)}
              onClick={() => void flip()}
            >
              {b.on ? 'Turn off' : 'Turn on'}
            </button>
          </div>
        )}
      </div>
      {b.detail && <p className="status-line">{b.detail}</p>}
      {b.legacy && <p className="status-line muted">{b.legacy}</p>}
      {said && <div className="banner banner-error">{said}</div>}
    </section>
  );
}
