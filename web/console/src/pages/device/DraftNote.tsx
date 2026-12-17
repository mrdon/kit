import { useState } from 'react';
import { api } from '../../api';

// "Write it for me" under a description box. Staff type a few words about
// the beer and get a description in the house style back in the box above,
// unsaved. The words stay in their field, so pressing again (with or
// without changing them) asks for another take; every draft already shown
// goes along, so the next one comes back different rather than the same
// sentence reworded.

export default function DraftNote({
  name,
  style,
  abv,
  onDraft,
}: {
  name: string;
  style?: string;
  abv?: string;
  onDraft: (text: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [words, setWords] = useState('');
  const [previous, setPrevious] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  if (!open) {
    return (
      <button className="btn btn-ghost device-btn-sm" type="button" disabled={!name.trim()} onClick={() => setOpen(true)}>
        Write it for me
      </button>
    );
  }

  async function draft() {
    setBusy(true);
    setErr(null);
    try {
      const r = await api.draftMenuPrintNote({ name, style, abv, note: words, previous });
      setPrevious((p) => [...p, r.text]);
      onDraft(r.text);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="draft-note">
      <label className="field">
        <span>A few words about it</span>
        <input
          value={words}
          placeholder="hazy, mango, soft, brewed for the Broncos"
          onChange={(e) => setWords(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && !busy) void draft();
          }}
        />
      </label>
      <div className="page-head-actions">
        <button className="btn device-btn-sm" type="button" disabled={busy} onClick={() => void draft()}>
          {busy ? 'Writing…' : previous.length === 0 ? 'Write it' : 'Try another'}
        </button>
        <span className="muted">
          {previous.length === 0 ? 'Fills the box above. Nothing is saved until you press Save.' : 'Change the words or just try again.'}
        </span>
      </div>
      {err && <p className="banner banner-error">{err}</p>}
    </div>
  );
}
