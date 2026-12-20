import { useState } from 'react';
import type { Agent, AgentEdit, AgentMeta } from '../../api';
import { EFFECTS } from './format';

// The draft is the whole form as strings and lists, so a number field can
// be empty while it is being typed.
export interface AgentDraft {
  name: string;
  charter: string;
  model: string;
  icon_emoji: string;
  home_channel: string;
  max_turns_per_run: string;
  max_runs_per_task: string;
  daily_budget_usd: string;
  roles: string[];
  tools: string[];
  note: string;
}

export const emptyDraft = (): AgentDraft => ({
  name: '',
  charter: '',
  model: 'anthropic:sonnet',
  icon_emoji: '',
  home_channel: '',
  max_turns_per_run: '20',
  max_runs_per_task: '5',
  daily_budget_usd: '5',
  roles: [],
  tools: [],
  note: '',
});

export const draftOf = (a: Agent): AgentDraft => ({
  name: a.name,
  charter: a.charter,
  model: a.model,
  icon_emoji: a.icon_emoji,
  home_channel: a.home_channel,
  max_turns_per_run: String(a.max_turns_per_run),
  max_runs_per_task: String(a.max_runs_per_task),
  daily_budget_usd: String(a.daily_budget_usd),
  roles: [...a.roles],
  tools: a.tools.map((t) => t.name),
  note: '',
});

// toEdit turns a draft into the request body. The server validates; this
// only refuses what cannot be sent at all (a number that is not one).
export function toEdit(d: AgentDraft): AgentEdit | string {
  const turns = Number(d.max_turns_per_run);
  const runs = Number(d.max_runs_per_task);
  const budget = Number(d.daily_budget_usd);
  if (!Number.isInteger(turns) || !Number.isInteger(runs)) {
    return 'The turn and try limits must be whole numbers.';
  }
  if (Number.isNaN(budget)) return 'The daily budget must be a number of dollars.';
  return {
    name: d.name.trim(),
    charter: d.charter,
    model: d.model.trim(),
    icon_emoji: d.icon_emoji.trim(),
    home_channel: d.home_channel.trim(),
    max_turns_per_run: turns,
    max_runs_per_task: runs,
    daily_budget_usd: budget,
    roles: d.roles,
    tools: d.tools,
    note: d.note.trim(),
  };
}

function toggle(list: string[], item: string): string[] {
  return list.includes(item) ? list.filter((x) => x !== item) : [...list, item].sort();
}

interface Props {
  meta: AgentMeta;
  draft: AgentDraft;
  onChange: (d: AgentDraft) => void;
  // Editing an existing agent shows the note field.
  editing: boolean;
}

// AgentForm is the fields of an agent: used to create one and to edit one.
// The parent owns the draft and the Save button.
export default function AgentForm({ meta, draft, onChange, editing }: Props) {
  const [filter, setFilter] = useState('');
  const set = <K extends keyof AgentDraft>(key: K, value: AgentDraft[K]) =>
    onChange({ ...draft, [key]: value });
  const models = meta.models.includes(draft.model) ? meta.models : [...meta.models, draft.model];
  const shown = meta.tools.filter(
    (t) => t.name.includes(filter.trim().toLowerCase()) || draft.tools.includes(t.name),
  );
  // A granted tool that can no longer be granted still shows, so it can
  // be taken away.
  const gone = draft.tools.filter((name) => !meta.tools.some((t) => t.name === name));

  return (
    <div className="stack-form">
      <div className="field-row">
        <label className="field">
          Name
          <input value={draft.name} onChange={(e) => set('name', e.target.value)} maxLength={80} />
        </label>
        <label className="field agent-field-narrow">
          Model
          <select value={draft.model} onChange={(e) => set('model', e.target.value)}>
            {models.map((m) => (
              <option key={m} value={m}>
                {m.replace('anthropic:', '')}
              </option>
            ))}
          </select>
        </label>
      </div>
      <label className="field">
        Charter
        <textarea
          className="agent-charter"
          value={draft.charter}
          onChange={(e) => set('charter', e.target.value)}
          rows={12}
        />
        <span className="field-note">
          The agent's standing instructions: what it is for and how it should work. It sees this
          and its task, nothing else.
        </span>
      </label>

      <div className="field">
        Roles
        <div className="agent-checks">
          {meta.roles.map((r) => (
            <label key={r} className="check">
              <input
                type="checkbox"
                checked={draft.roles.includes(r)}
                onChange={() => set('roles', toggle(draft.roles, r))}
              />
              {r}
            </label>
          ))}
        </div>
        <span className="field-note">
          It can be given tasks in these roles, and sees what their members see.
        </span>
      </div>

      <div className="field">
        Tools
        <input
          className="agent-tool-filter"
          placeholder="Filter tools"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
        {Object.entries(EFFECTS).map(([effect, info]) => {
          const tools = shown.filter((t) => t.effect === effect);
          if (tools.length === 0) return null;
          return (
            <fieldset key={effect} className="agent-tool-group">
              <legend>
                <span className={`agent-effect agent-effect-${effect}`}>{info.label}</span>
                <span className="field-note">{info.hint}</span>
              </legend>
              <div className="agent-checks">
                {tools.map((t) => (
                  <label key={t.name} className="check">
                    <input
                      type="checkbox"
                      checked={draft.tools.includes(t.name)}
                      onChange={() => set('tools', toggle(draft.tools, t.name))}
                    />
                    <code>{t.name}</code>
                  </label>
                ))}
              </div>
            </fieldset>
          );
        })}
        {gone.map((name) => (
          <label key={name} className="check">
            <input type="checkbox" checked onChange={() => set('tools', toggle(draft.tools, name))} />
            <code>{name}</code> <span className="field-note">no longer grantable</span>
          </label>
        ))}
      </div>

      <div className="field-row">
        <label className="field">
          Turns per run
          <input
            inputMode="numeric"
            value={draft.max_turns_per_run}
            onChange={(e) => set('max_turns_per_run', e.target.value)}
          />
        </label>
        <label className="field">
          Tries per task
          <input
            inputMode="numeric"
            value={draft.max_runs_per_task}
            onChange={(e) => set('max_runs_per_task', e.target.value)}
          />
        </label>
        <label className="field">
          Daily budget (USD)
          <input
            inputMode="decimal"
            value={draft.daily_budget_usd}
            onChange={(e) => set('daily_budget_usd', e.target.value)}
          />
        </label>
      </div>
      <div className="field-row">
        <label className="field">
          Home channel
          <input
            placeholder="C0123ABCD"
            value={draft.home_channel}
            onChange={(e) => set('home_channel', e.target.value)}
          />
          <span className="field-note">
            A Slack channel ID it may post in for work that did not start in Slack. Empty: nowhere.
          </span>
        </label>
        <label className="field agent-field-narrow">
          Slack icon
          <input
            placeholder=":memo:"
            value={draft.icon_emoji}
            onChange={(e) => set('icon_emoji', e.target.value)}
          />
        </label>
      </div>
      {editing && (
        <label className="field">
          Why this change (optional)
          <input
            value={draft.note}
            onChange={(e) => set('note', e.target.value)}
            maxLength={500}
            placeholder="Kept with the change in the agent's history"
          />
        </label>
      )}
    </div>
  );
}
