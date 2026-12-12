import { useState } from 'react';
import { api, type MenuDecor as Decor } from '../api';
import { usePolled } from '../usePolled';

// The decoration switch: holiday lights, bunting and the like along the top
// of the screen. Follow the calendar, turn it off, or show one theme now.
// Each pick saves straight away, as the 86 checklist does.

export default function MenuDecor() {
  const [data, setData] = useState<Decor | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);

  usePolled(() =>
    api
      .menuDecor()
      .then((d) => {
        if (!saving) setData(d);
      })
      .catch((e) => setErr(e instanceof Error ? e.message : String(e))),
  );

  async function pick(mode: string) {
    if (!data || saving || mode === data.mode) return;
    setSaving(true);
    setSaved(false);
    setErr(null);
    try {
      setData(await api.saveMenuDecor(mode));
      setSaved(true);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  }

  const showing = data?.themes.find((t) => t.key === data.active);

  const option = (mode: string, label: string, note?: string, preview?: string) => (
    <label className="check" key={mode} style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
      <input
        type="radio"
        name="menu-decor"
        checked={data?.mode === mode}
        disabled={saving}
        onChange={() => pick(mode)}
      />
      <span>
        {label}
        {note && <span className="muted"> &middot; {note}</span>}
        {preview && (
          <img
            src={preview}
            alt=""
            style={{ display: 'block', height: 22, width: 'auto', maxWidth: '100%', objectFit: 'cover', objectPosition: 'left', background: '#1b2b38', borderRadius: 4, marginTop: 4, aspectRatio: '480 / 60' }}
          />
        )}
      </span>
    </label>
  );

  return (
    <section className="panel">
      <h2 className="panel-title">Decorations</h2>
      <p className="card-desc">
        A string of holiday lights, hearts, shamrocks or bunting along the top
        of the screen. Follow the calendar and each one shows for the days
        around its holiday. Pick a theme to show it now, or turn them off for
        a private event. The screen follows within a minute.
      </p>
      {!data && !err && <p className="muted">Loading…</p>}
      {data && (
        <>
          <p className="muted">
            {showing ? `Showing now: ${showing.label}.` : 'Nothing showing now.'}
          </p>
          {option('auto', 'Follow the calendar')}
          {option('off', 'Off')}
          <p className="muted">Show one now</p>
          {data.themes.map((t) => option(t.key, t.label, t.when, t.preview))}
        </>
      )}
      <div className="drawer-actions">
        {saving && <span className="muted">Saving…</span>}
        {saved && !saving && <span className="muted">Saved. The screen follows it now.</span>}
        {err && <span className="banner banner-error">{err}</span>}
      </div>
    </section>
  );
}
