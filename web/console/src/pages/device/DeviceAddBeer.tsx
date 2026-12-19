import { useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { api, type MenuBeerAdd, type MenuBeers } from '../../api';
import { useSetChatContext } from '../../chatContext';
import DraftNote from './DraftNote';

// A beer pouring before it is on the Untappd board. Adding it here puts it
// on the wall and the paper menu and into Square straight away, priced like
// a beer already on. It stays until Untappd lists the same beer; then the
// Untappd row takes over and Kit removes this one by itself.

const BLANK: MenuBeerAdd = { name: '', section: '', style: '', abv: '', like: '', note: '', prices: {} };

export default function DeviceAddBeer() {
  useSetChatContext('the add a beer page on a taproom device');
  const [data, setData] = useState<MenuBeers | null>(null);
  const [beer, setBeer] = useState<MenuBeerAdd>(BLANK);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [done, setDone] = useState<{ name: string; square: string[] } | null>(null);
  const [syncing, setSyncing] = useState(false);
  const [synced, setSynced] = useState<string[] | null>(null);
  // Once someone picks a beer by hand, the suggestion stops following the
  // style and ABV, so it never overrides a choice.
  const [picked, setPicked] = useState(false);

  useEffect(() => {
    api
      .menuBeers()
      .then(setData)
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)));
  }, []);

  // Suggest the beer it is priced like from the style and ABV, after a
  // pause in typing, until someone picks one themselves.
  useEffect(() => {
    if (picked || (!beer.style.trim() && !beer.abv.trim())) return;
    const t = setTimeout(() => {
      api
        .suggestMenuLike(beer.style, beer.abv)
        .then((r) => {
          if (r.like) setBeer((b) => ({ ...b, like: r.like, prices: {} }));
        })
        .catch(() => {});
    }, 400);
    return () => clearTimeout(t);
  }, [beer.style, beer.abv, picked]);

  const set = (patch: Partial<MenuBeerAdd>) => setBeer((b) => ({ ...b, ...patch }));
  const pickLike = (name: string) => {
    setPicked(name !== '');
    set({ like: name, prices: {} });
  };
  const like = data?.like.find((l) => l.name === beer.like);
  const ready = beer.name.trim() !== '' && beer.like !== '';

  async function add() {
    setBusy(true);
    setErr(null);
    setDone(null);
    try {
      const r = await api.addMenuBeer(beer);
      setData(r);
      setDone({ name: beer.name.trim(), square: r.square });
      setBeer(BLANK);
      setPicked(false);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  // Untappd changed during service (a keg blew, a new one went on): bring
  // Square in line now instead of at 4am.
  async function sync() {
    setSyncing(true);
    setErr(null);
    setSynced(null);
    try {
      const r = await api.syncMenuBeers();
      setData(r);
      setSynced(r.square);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSyncing(false);
    }
  }

  async function remove(name: string) {
    setErr(null);
    try {
      setData(await api.removeMenuBeer(name));
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }

  return (
    <div className="page device-wide">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <Link to="/device/menu">Menu</Link>
          <span className="crumb-sep">/</span>
          <span>Add a beer</span>
        </nav>
        <h1>Add a beer</h1>
        <p className="page-sub">
          For a beer that is pouring but not on Untappd yet. It goes on the screen, the paper menu and Square now, and
          comes off by itself once Untappd has it.
        </p>
        <div className="page-head-actions">
          <button className="btn btn-ghost" type="button" disabled={syncing} onClick={() => void sync()}>
            {syncing ? 'Syncing… (Square takes a few seconds)' : 'Sync from Untappd'}
          </button>
        </div>
      </div>
      {err && <p className="banner banner-error">{err}</p>}
      {synced && (
        <p className="banner">
          {synced.length > 0 ? `Square: ${synced.join('; ')}.` : 'Square already matches Untappd.'}
        </p>
      )}
      {done && (
        <p className="banner">
          {done.name} is on the menu.{' '}
          {done.square.length > 0 ? `Square: ${done.square.join('; ')}.` : 'Square already had everything it needs.'}
        </p>
      )}

      <section className="panel">
        <div className="field-row">
          <label className="field">
            <span>Name</span>
            <input value={beer.name} placeholder="Mango Orbit" onChange={(e) => set({ name: e.target.value })} />
          </label>
          <label className="field">
            <span>Style</span>
            <input value={beer.style} placeholder="IPA - Hazy" onChange={(e) => set({ style: e.target.value })} />
          </label>
          <label className="field">
            <span>ABV</span>
            <input value={beer.abv} placeholder="6.5" inputMode="decimal" onChange={(e) => set({ abv: e.target.value })} />
          </label>
        </div>
        <div className="field-row">
          <label className="field">
            <span>Priced like</span>
            <select value={beer.like} onChange={(e) => pickLike(e.target.value)}>
              <option value="">{beer.style || beer.abv ? 'Pick a beer on tap' : 'Type the style and ABV, or pick one'}</option>
              {data?.like.map((l) => (
                <option key={l.name} value={l.name}>
                  {l.name} ({[l.style, l.abv].filter(Boolean).join(', ')})
                </option>
              ))}
            </select>
          </label>
          <label className="field">
            <span>Section</span>
            <select value={beer.section} onChange={(e) => set({ section: e.target.value })}>
              <option value="">{like ? `${like.section}, like ${like.name}` : 'Same as the beer it is priced like'}</option>
              {data?.sections.map((s) => (
                <option key={s} value={s}>
                  {s}
                </option>
              ))}
            </select>
          </label>
        </div>
        {like && (
          <div className="field-row">
            {like.pours.map((p) => (
              <label className="field" key={p.label}>
                <span>{p.label}</span>
                <input
                  value={beer.prices[p.label] ?? p.price}
                  inputMode="decimal"
                  onChange={(e) => set({ prices: { ...beer.prices, [p.label]: e.target.value } })}
                />
              </label>
            ))}
          </div>
        )}
        <label className="field">
          <span>Description for the paper menu</span>
          <textarea
            className="device-note"
            rows={3}
            value={beer.note}
            placeholder="Optional. You can also write it later on the descriptions page."
            onChange={(e) => set({ note: e.target.value })}
          />
        </label>
        <DraftNote name={beer.name} style={beer.style} abv={beer.abv} onDraft={(text) => set({ note: text })} />
        <div className="page-head-actions">
          <button className="btn" type="button" disabled={!ready || busy} onClick={() => void add()}>
            {busy ? 'Adding… (Square takes a few seconds)' : 'Add to the menu and Square'}
          </button>
        </div>
      </section>

      {data && data.beers.length > 0 && (
        <section className="panel">
          <h2 className="panel-title">Added by hand, waiting for Untappd</h2>
          <ul className="card-list">
            {data.beers.map((b) => (
              <li key={b.name} className="card">
                <div className="card-main">
                  <div className="card-title">
                    {b.name}
                    <span className="muted">
                      {' '}
                      · {[b.section, b.style, b.abv, b.price].filter(Boolean).join(' · ')}
                    </span>
                  </div>
                </div>
                <button className="btn btn-ghost device-btn-sm" type="button" onClick={() => void remove(b.name)}>
                  Take off the menu
                </button>
              </li>
            ))}
          </ul>
        </section>
      )}
    </div>
  );
}
