import { useState } from 'react';
import { Link } from 'react-router-dom';
import { api, type HappyHour } from '../../api';
import { useSetChatContext } from '../../chatContext';
import { usePolled } from '../../usePolled';

// Happy hour, from the bar iPad: is it on, and which beers are on it. It
// runs on the schedule an admin sets; there is no switch here. The schedule
// and price are decisions made on the admin page, the beer list is
// something the bar changes as kegs come and go.

export default function DeviceHappyHour() {
  useSetChatContext('the happy hour switch on a taproom device');
  const [data, setData] = useState<HappyHour | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  // Polled, so the heading turns over at the start and end of happy hour
  // and a beer ticked on the other iPad shows up here.
  usePolled(() =>
    api
      .happyHour()
      .then(setData)
      .catch((e) => setErr(e instanceof Error ? e.message : String(e))),
  );

  // Which beers are on happy hour. Each tick saves the whole setting back
  // with the beers changed, the same call the admin page makes, so the
  // schedule and price it was given stay as they were. Square follows within
  // a minute.
  async function toggleBeer(name: string) {
    if (!data || saving) return;
    const same = (a: string, b: string) => a.trim().toLowerCase() === b.trim().toLowerCase();
    const on = data.config.beers.some((b) => same(b, name));
    const beers = on ? data.config.beers.filter((b) => !same(b, name)) : [...data.config.beers, name];
    setSaving(true);
    setErr(null);
    try {
      setData(await api.saveHappyHour({ ...data.config, beers }));
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  }

  const tapNames = data?.taps.map((t) => t.name) ?? [];
  const offBoard = (data?.config.beers ?? []).filter(
    (b) => !tapNames.some((n) => n.trim().toLowerCase() === b.trim().toLowerCase()),
  );

  return (
    <div className="page">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <Link to="/device/menu">Menu</Link>
          <span className="crumb-sep">/</span>
          <span>Happy hour</span>
        </nav>
        <h1>{data ? (data.on_now ? `Happy hour is on${data.until ? ` until ${data.until}` : ''}` : 'Happy hour is off') : 'Happy hour'}</h1>
        <p className="page-sub">
          {data?.configured
            ? 'It runs on the schedule an admin set. The board and Square follow it by themselves.'
            : 'Nothing set up yet: an admin needs to set the price and the hours first.'}
        </p>
      </div>
      {err && <p className="banner banner-error">{err}</p>}
      {data && (
        <section className="panel device-checklist">
          <h2 className="panel-title">
            Beers on happy hour{data.config.size ? ` · ${data.config.size}` : ''}
          </h2>
          <p className="card-desc">
            Tick a beer to put it on happy hour at the set price; untick to take it off. Each tick saves straight away.
          </p>
          {data.taps.length === 0 && offBoard.length === 0 && <p className="muted">Nothing on the board yet.</p>}
          {data.taps.map((t) => (
            <label className="check" key={t.name} style={{ display: 'flex' }}>
              <input
                type="checkbox"
                checked={data.config.beers.some((b) => b.trim().toLowerCase() === t.name.trim().toLowerCase())}
                disabled={saving || !data.configured}
                onChange={() => void toggleBeer(t.name)}
              />
              {t.name}
              {t.price ? <span className="muted"> · {t.price} {t.size}</span> : null}
            </label>
          ))}
          {offBoard.map((b) => (
            <label className="check" key={b} style={{ display: 'flex' }}>
              <input type="checkbox" checked disabled={saving || !data.configured} onChange={() => void toggleBeer(b)} />
              {b} <span className="muted"> · not on tap right now</span>
            </label>
          ))}
          {saving && <p className="muted">Saving…</p>}
        </section>
      )}
    </div>
  );
}
