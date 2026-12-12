import { useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { api, type TapSignGlass, type TapSigns } from '../../api';
import { useSetChatContext } from '../../chatContext';
import { SLUG } from '../../workspace';
import { PdfPane } from './PdfPane';

// Print the square signs that hang above the taps. Tick the taps that need
// one, shorten a name if Untappd's is too long for a card, add blank
// write-in signs for emergencies, and print: four to a sheet, for laminating.
//
// The corner says what glass to pour into: blank for a pint, the size alone,
// or the size and a T for a tulip. It follows the Untappd size (a pour under
// 16oz is a tulip), and the three buttons on each row, labelled with exactly
// what will print, are for the exceptions. That choice is the one thing that
// saves, kept by beer name so a beer that comes back keeps it. The name edits
// are for this print only and never reach the board.

const MAX_BLANKS = 8;

const GLASSES: TapSignGlass[] = ['blank', 'size', 'tulip'];

// A button's label is what the corner will print with it chosen.
function glassLabel(g: TapSignGlass, size: string): string {
  const s = size.replace(/\s+/g, '') || 'size';
  if (g === 'blank') return '—';
  return g === 'tulip' ? `${s} T` : s;
}

export default function DeviceTapSigns() {
  useSetChatContext('the tap signs page on a taproom device');
  const [data, setData] = useState<TapSigns | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [picked, setPicked] = useState<Set<string>>(new Set());
  const [names, setNames] = useState<Record<string, string>>({});
  const [blanks, setBlanks] = useState(0);
  const [saving, setSaving] = useState(false);
  // The PDF is made when asked for; any change after that hides it, so what
  // is on screen is always what would print.
  const [shownAt, setShownAt] = useState<number | null>(null);

  useEffect(() => {
    api
      .tapSigns()
      .then(setData)
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)));
  }, []);

  const taps = data?.taps ?? [];
  const count = taps.filter((t) => picked.has(t.name)).length + blanks;

  function changed() {
    setShownAt(null);
  }

  function toggle(name: string) {
    const next = new Set(picked);
    if (next.has(name)) next.delete(name);
    else next.add(name);
    setPicked(next);
    changed();
  }

  function pickAll(on: boolean) {
    setPicked(on ? new Set(taps.map((t) => t.name)) : new Set());
    changed();
  }

  async function setGlass(name: string, glass: TapSignGlass) {
    if (saving) return;
    setSaving(true);
    setErr(null);
    try {
      setData(await api.saveTapSignCorner(name, glass));
      changed();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  }

  function pdfSrc(at: number): string {
    const q = new URLSearchParams();
    for (const t of taps) {
      if (!picked.has(t.name)) continue;
      q.append('n', names[t.name] ?? t.name);
      q.append('c', t.corner);
    }
    q.set('blank', String(blanks));
    q.set('t', String(at));
    return `/${SLUG}/menu/tap-signs.pdf?${q.toString()}`;
  }

  return (
    <div className="page">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <span>Tap signs</span>
        </nav>
        <h1>Tap signs</h1>
        <p className="page-sub">
          Tick the taps that need a sign and print. Four to a sheet, ready to laminate and cut.
          The buttons on the right are what the corner prints: blank for a pint, the size, or the
          size and a T for a tulip. Pours under 16oz start as a tulip.
        </p>
      </div>
      {err && <p className="banner banner-error">{err}</p>}
      {!data && !err && <p className="muted">Loading…</p>}
      {data && taps.length === 0 && <p className="muted">Nothing on the board yet.</p>}

      {taps.length > 0 && (
        <section className="device-actions device-actions-row">
          <button className="btn device-btn-sm tap-sign-quiet" type="button" onClick={() => pickAll(true)}>
            Tick all
          </button>
          <button className="btn device-btn-sm tap-sign-quiet" type="button" onClick={() => pickAll(false)}>
            Clear
          </button>
        </section>
      )}

      <section className="tap-sign-list">
        {taps.map((t) => {
          return (
            <div className={`tap-sign-row${picked.has(t.name) ? ' picked' : ''}`} key={t.name}>
              <input
                type="checkbox"
                aria-label={`Print ${t.name}`}
                checked={picked.has(t.name)}
                onChange={() => toggle(t.name)}
              />
              <input
                className="tap-sign-name"
                value={names[t.name] ?? t.name}
                aria-label={`Name on the ${t.name} sign`}
                onChange={(e) => {
                  setNames({ ...names, [t.name]: e.target.value });
                  changed();
                }}
              />
              <div className="tap-sign-glass" role="group" aria-label={`Corner of the ${t.name} sign`}>
                {GLASSES.map((g) => (
                  <button
                    key={g}
                    type="button"
                    className={`btn device-btn-sm${t.glass === g ? '' : ' tap-sign-quiet'}`}
                    disabled={saving || (g !== 'blank' && !t.size)}
                    aria-pressed={t.glass === g}
                    title={t.marked ? 'Set by hand' : 'Follows the size'}
                    onClick={() => t.glass !== g && setGlass(t.name, g)}
                  >
                    {glassLabel(g, t.size)}
                  </button>
                ))}
              </div>
            </div>
          );
        })}
      </section>

      <section className="device-group">
        <p className="device-group-label">Blank signs, to write on with a dry-erase marker</p>
        <div className="device-actions device-actions-row tap-sign-blanks">
          <button
            className="btn device-btn-sm"
            type="button"
            disabled={blanks === 0}
            onClick={() => {
              setBlanks(blanks - 1);
              changed();
            }}
          >
            −
          </button>
          <span className="tap-sign-count">{blanks}</span>
          <button
            className="btn device-btn-sm"
            type="button"
            disabled={blanks >= MAX_BLANKS}
            onClick={() => {
              setBlanks(blanks + 1);
              changed();
            }}
          >
            +
          </button>
        </div>
      </section>

      <section className="device-actions device-group">
        <button
          className="btn device-btn"
          type="button"
          disabled={count === 0}
          onClick={() => setShownAt(Date.now())}
        >
          {count === 0 ? 'Pick a sign' : `Make ${count} sign${count === 1 ? '' : 's'}`}
        </button>
      </section>
      {shownAt !== null && <PdfPane src={pdfSrc(shownAt)} title="Tap signs" />}
    </div>
  );
}
