import { Link, useLocation } from 'react-router-dom';
import type { Me } from './api';

// The chrome and the home screen a paired device sees. One shell serves
// every device kind: the trivia laptop is this shell showing a single tile,
// the bar iPad shows four or five. Which tiles appear is decided by the
// capabilities the admin ticked at pairing; the server enforces the same
// list on every API behind them.

interface DeviceTile {
  cap: string;
  // A client route, or an absolute href that opens in a new tab (the
  // printed menu is a PDF: Safari's share sheet is how it reaches AirPrint).
  to?: string;
  href?: string;
  title: string;
  blurb: string;
  // Tiles in a group sit behind one tile on the home screen rather than on
  // it. The menu's settings are the first: a bar device holding all of them
  // would otherwise spend half its home screen on jobs done once a week.
  group?: 'menu';
}

// One tile per job, each behind a capability; the menu's sit behind one Menu tile. A device holding every taproom capability plus
// trivia and Hoppers shows them all; the trivia laptop shows one.
const DEVICE_TILES: DeviceTile[] = [
  {
    cap: 'menu.happy_hour',
    to: '/device/happy-hour',
    title: 'Happy hour',
    group: 'menu',
    blurb: 'Start it or end it. The board and Square follow.',
  },
  {
    cap: 'menu.eighty_six',
    to: '/device/86',
    title: '86',
    blurb: 'Out of a beer? Tick it and the screen and the menu drop it.',
  },
  {
    cap: 'menu.decor',
    to: '/device/decor',
    title: 'Decorations',
    group: 'menu',
    blurb: 'Holiday lights along the top of the screen. On, off, or a theme.',
  },
  {
    cap: 'menu.print',
    to: '/device/print',
    title: 'Print the menu',
    group: 'menu',
    blurb: 'Refresh the tap list, then print the paper menu.',
  },
  {
    cap: 'menu.print',
    to: '/device/add-beer',
    title: 'Add a beer',
    group: 'menu',
    blurb: 'Pouring a beer Untappd does not list yet? Put it on the menu and in Square.',
  },
  {
    cap: 'menu.print',
    to: '/device/tap-signs',
    title: 'Tap signs',
    blurb: 'Print the square signs above the taps, four to a sheet.',
  },
  {
    cap: 'events.topper',
    to: '/device/topper',
    title: 'Table topper',
    blurb: 'Print the week’s events card, or a ready-made one like happy hour.',
  },
  {
    cap: 'events.topper',
    to: '/device/sign',
    title: 'Entrance sign',
    blurb: 'Print today’s events for the stand by the door.',
  },
  {
    cap: 'menu.gluten_reduced',
    to: '/device/gluten-reduced',
    title: 'Gluten reduced',
    group: 'menu',
    blurb: 'Tick the beers that are. The screen and the menu mark them.',
  },
  {
    cap: 'kiosk.repoint',
    to: '/device/screens',
    title: 'Wall screens',
    blurb: 'Change what a screen is showing.',
  },
  {
    cap: 'cogs.log',
    to: '/cogs',
    title: 'Brewhouse',
    blurb: 'Tanks, brew day, packaging and the weekly count.',
  },
  {
    cap: 'trivia.host',
    to: '/trivia',
    title: 'Host trivia',
    blurb: 'Run tonight’s quiz: the board, the timer, the scores.',
  },
  {
    cap: 'hoppers.host',
    to: '/hoppers',
    title: 'Host Hoppers',
    blurb: 'Start the frog race and move it on between races.',
  },
];

// The Menu tile stands in for the menu group on the home screen. 86 stays
// out of the group: it is the one menu job done mid-rush.
const MENU_TILE: DeviceTile = {
  cap: '',
  to: '/device/menu',
  title: 'Menu',
  blurb: 'Happy hour, printing the menu, gluten reduced and the screen’s decorations.',
};

function allowedTiles(me: Me): DeviceTile[] {
  const caps = new Set(me.capabilities ?? []);
  return DEVICE_TILES.filter((t) => caps.has(t.cap));
}

// The home screen's tiles: everything this device may do, with the menu
// group folded into one Menu tile, placed where its first member would be.
export function deviceTiles(me: Me): DeviceTile[] {
  const out: DeviceTile[] = [];
  for (const t of allowedTiles(me)) {
    if (!t.group) out.push(t);
    else if (!out.includes(MENU_TILE)) out.push(MENU_TILE);
  }
  return out;
}

// The tiles behind the Menu tile.
export function menuTiles(me: Me): DeviceTile[] {
  return allowedTiles(me).filter((t) => t.group === 'menu');
}

function TileGrid({ tiles }: { tiles: DeviceTile[] }) {
  return (
    <section className="device-tile-grid">
      {tiles.map((t) =>
        t.href ? (
          <a key={t.href} href={t.href} target="_blank" rel="noopener" className="tile device-tile">
            <span className="tile-title">{t.title}</span>
            <span className="tile-blurb">{t.blurb}</span>
          </a>
        ) : (
          <Link key={t.to} to={t.to ?? '/'} className="tile device-tile">
            <span className="tile-title">{t.title}</span>
            <span className="tile-blurb">{t.blurb}</span>
          </Link>
        ),
      )}
    </section>
  );
}

// The Menu tile's page: the menu jobs this device may do.
export function DeviceMenu({ me }: { me: Me }) {
  return (
    <div className="page">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <span>Menu</span>
        </nav>
      </div>
      <TileGrid tiles={menuTiles(me)} />
    </div>
  );
}

// The bar's one control is a Home button, shown everywhere but home. A
// brand link alone reads as decoration on a tablet; a labelled button with
// a chevron reads as "back to the tiles", which is the only navigation a
// device has.
export function DeviceBar({ me }: { me: Me }) {
  const atHome = useLocation().pathname === '/';
  return (
    <header className="devicebar">
      <div className="devicebar-left">
        {!atHome && (
          <Link to="/" className="devicebar-home">
            <span aria-hidden="true">‹</span> Home
          </Link>
        )}
        <span className="devicebar-brand">
          {me.workspace_icon_url && (
            <img src={me.workspace_icon_url} alt="" width={28} height={28} className="topbar-icon" />
          )}
          <span>{me.workspace_name}</span>
        </span>
      </div>
      <span className="devicebar-label">{me.label}</span>
    </header>
  );
}

export function DeviceHome({ me }: { me: Me }) {
  // The shell re-reads /me on a timer, so an admin editing this device's
  // capabilities, or unpairing it, shows here without anyone touching the
  // device. Unpairing makes /me 401, which bounces to login.
  const tiles = deviceTiles(me);
  return (
    <div className="page">
      <div className="page-head">
        <h1>{me.label}</h1>
      </div>
      {tiles.length === 0 ? (
        <p className="device-empty">
          This device has nothing to do yet. An admin can give it something on the Devices page.
        </p>
      ) : (
        <TileGrid tiles={tiles} />
      )}
    </div>
  );
}
