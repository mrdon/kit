import { useEffect, useState } from 'react';
import { api, type AgentSpend } from '../../api';
import { usd } from './format';

// Spend shows what an agent cost each day against its daily budget. Costs
// are Kit's estimate from token counts, the same figure the budget uses.
export default function Spend({ agentId }: { agentId: string }) {
  const [spend, setSpend] = useState<AgentSpend | null>(null);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    api.agentSpend(agentId, 14).then(setSpend).catch((e) => setErr(e.message));
  }, [agentId]);

  if (err) return <div className="banner banner-error">{err}</div>;
  if (!spend) return <p className="muted">Loading spend…</p>;
  const budget = spend.daily_budget_usd;
  const top = Math.max(budget, ...spend.days.map((d) => d.cost_usd), 0.01);
  const total = spend.days.reduce((sum, d) => sum + d.cost_usd, 0);

  return (
    <section className="panel">
      <p className="status-line">
        {usd(spend.today_usd)} of {usd(budget)} spent today. {usd(total)} over the last{' '}
        {spend.days.length} days ({spend.timezone}). Costs are estimates from token counts.
      </p>
      <table className="agent-table agent-spend">
        <thead>
          <tr>
            <th>Day</th>
            <th>Against budget</th>
            <th className="num">Cost</th>
            <th className="num">Runs</th>
            <th className="num">Skipped</th>
          </tr>
        </thead>
        <tbody>
          {[...spend.days].reverse().map((d) => {
            const over = budget > 0 && d.cost_usd >= budget;
            return (
              <tr key={d.day}>
                <td>{d.day}</td>
                <td>
                  <div className="agent-bar" title={`${usd(d.cost_usd, 4)} of ${usd(budget)}`}>
                    <div
                      className={over ? 'agent-bar-fill agent-bar-over' : 'agent-bar-fill'}
                      style={{ width: `${Math.min(100, (d.cost_usd / top) * 100)}%` }}
                    />
                    {budget > 0 && (
                      <div className="agent-bar-budget" style={{ left: `${(budget / top) * 100}%` }} />
                    )}
                  </div>
                </td>
                <td className="num">{usd(d.cost_usd, 4)}</td>
                <td className="num">{d.runs}</td>
                <td className="num">{d.skipped > 0 ? d.skipped : ''}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
      <p className="field-note">
        The line marks the daily budget. Skipped counts runs that were not started because the
        budget was already spent that day.
      </p>
    </section>
  );
}
