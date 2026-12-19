// More frog looks: the hats added after frog.js grew too long to hold them.
// hatSVG (frog.js) falls through to lookSVG for any hat it does not draw
// itself, and hands over its drawing helpers in k so these share the same
// ink-and-marker strokes. Same rules as frog.js: see the note at its top.

import { gravityLogoSVG } from './frog.js';

// k: st style string, S filled shape, L ink line, O outlined
// stroke, dot ink-ringed dot (see hatSVG).
export function lookSVG(hat, color, k) {
  const { st, S, L, O, dot } = k;
  switch (hat) {
    case "finance": {
      // orange knit beanie with a big fluffy brown bobble on top
      const pom = (cx, cy, r, n) => {
        let d = "";
        for (let i = 0; i < n; i++) {
          const a0 = (i / n) * Math.PI * 2, a1 = ((i + 1) / n) * Math.PI * 2, am = (a0 + a1) / 2, rr = r * (i % 2 ? 1.22 : 1.3);
          const p = (a, k) => `${(cx + k * Math.cos(a)).toFixed(2)} ${(cy + k * Math.sin(a)).toFixed(2)}`;
          d += (i ? " " : `M${p(a0, r)}`) + ` Q${p(am, rr)} ${p(a1, r)}`;
        }
        return d + " Z";
      };
      return S("M-14.5 -1 C-15.5 -11 -9 -17.5 0 -17.5 C9 -17.5 15.5 -11 14.5 -1 Z", "#f0801e", { band: "#c25a0c" }) +
        L("M-6 -16 C-8 -11 -8.5 -6 -8 -2 M1 -17.5 C0.5 -12 0.5 -6 0.8 -2 M8 -16 C9 -11 9.5 -6 9 -2", 1, "#9a4508") +
        S("M-16 -3.5 C-6 -5 6 -5 16 -3.5 L15.6 2.5 C6 1 -6 1 -15.6 2.5 Z", "#d9620f", { band: "#a84a08", w: 1.7 }) +
        L("M-12 -3.6 L-12 1.8 M-8 -4.2 L-8 1.2 M-4 -4.5 L-4 0.9 M0 -4.6 L0 0.8 M4 -4.5 L4 0.9 M8 -4.2 L8 1.2 M12 -3.6 L12 1.8", 0.9, "#7a3404") +
        S(pom(0.6, -24.6, 7.4, 14), "#8b5a2b", { band: "#5c3a1a", op: 0.92 }) +
        L("M-3.6 -27 l1.6 1.2 M1 -29.4 l0.4 1.8 M4.2 -26.6 l-1.4 1.2 M-1.4 -23.2 l1.6 0.6 M3.6 -22 l-0.6 -1.6 M-4.4 -22.4 l1.4 -1", 1, "#4a2c12") +
        L("M-3.4 -29.4 C-1.6 -30.8 0.8 -31 2.6 -30.4", 1.3, "#c9955f");
    }
    case "construction": {
      // Jamie's (Customer of the Year) hat: a New Era 9FIFTY flat-bill
      // snapback in "Flag Dark Green" -- tall structured front, dead-flat
      // bill, diamond-knit fabric all round, eyelets, a button on top, the
      // snap strap at the back, and the Gravity logo embroidered on the front.
      const G = "#1f4d3e", knit = [];
      for (let y = -15; y <= -2; y += 2.2) {
        for (let x = -11 + (Math.round(y * 10) % 44 === 0 ? 0 : 1.1); x <= 12.6; x += 2.2) {
          if (((x - 0.6) / 13.4) ** 2 + ((y + 0.4) / 16.8) ** 2 < 0.8 && !(x < -2 && y > -13 && y < -3.6)) knit.push(`M${x.toFixed(1)} ${y.toFixed(1)} h0.01`);
        }
      }
      return S("M-12.6 -0.4 C-13.8 -8 -11.8 -15.8 -2 -17 C8 -17.6 14.4 -10.6 13.8 -0.4 C5 1 -5 1 -12.6 -0.4 Z", G, { band: "#0f2a21", op: 0.94 }) +
        L(knit.join(" "), 0.8, "#33604f") +
        L("M-1.6 -17 C-3 -11 -3.2 -5 -2.8 0.6 M-1.6 -17 C5 -12.6 8 -6.4 8.6 0.2", 1, "#0b1f18") +
        L("M-11.4 -3 C-12.2 -9 -10.4 -14.6 -3.4 -15.8", 0.9, "#6fa38c") +
        dot(-0.4, -13.8, 0.55, "#0b1f18") + dot(5.6, -10.4, 0.55, "#0b1f18") +
        dot(-1.6, -17.3, 1.3, G) +
        // the snapback strap across the opening at the back
        S("M8.8 0.4 C9.4 -2.8 11.6 -3.8 13.7 -2.2 L13.8 -0.4 C12.2 0 10.6 0.3 8.8 0.4 Z", "#0b1f18", { band: false, op: 0.9, w: 1.2 }) +
        L("M9.4 -0.9 L13.6 -1.4", 1.1, "#173d30") +
        // flat bill, straight out the front
        S("M-11.8 -1.6 C-17 -1.9 -23 -1.5 -27.2 -0.8 L-26.8 2 C-20 2.2 -11 1.8 -4.8 1.2 C-7.2 0.2 -9.6 -0.8 -11.8 -1.6 Z", "#183f32", { band: "#0b221a", op: 0.94 }) +
        L("M-12.4 -0.2 C-17 -0.4 -22 -0.1 -25.8 0.4 M-12.8 0.8 C-17.4 0.7 -22 0.9 -25.6 1.3", 0.7, "#6fa38c") +
        `<g transform="translate(-7.4 -8.4) rotate(-6)">${gravityLogoSVG(4.6)}</g>`;
    }
    case "baron": {
      // property baron: a gold-rimmed monocle over the near eye on a little
      // gold chain. Drawn in head coordinates over the eyes (HAT_FIT 0,0).
      const ring = "M30.2 26.4 A7.4 7.4 0 1 0 45 26.4 A7.4 7.4 0 1 0 30.2 26.4 Z";
      const chain = "M43.6 31.2 C46.6 35 45.6 40 47.6 44.6 C48.6 47 50.4 48.4 52 49";
      return `<path d="${ring}" style="${st({ fill: "#dff3ff", "fill-opacity": 0.18, stroke: "none" })}"/>` +
        L(chain, 2.6) + `<path d="${chain}" style="${st({ fill: "none", stroke: "#f1c40f", "stroke-width": 1.3, "stroke-dasharray": "1.4 0.9", "stroke-linecap": "round" })}"/>` +
        O(ring, "#e0b020", 1.6) +
        L("M33.4 30 C32.4 27.4 33.2 24.4 35.6 22.6", 1, "#ffffffdd") +
        dot(52.2, 49.2, 1.1, "#f1c40f");
    }
    case "growler": {
      // Mr 2:58: a 64oz amber glass growler with a screw cap, a finger loop
      // at the neck and a Gravity label.
      return O("M2.8 -24.4 C8.4 -25.4 10 -20.6 7.2 -18", "#a2601a", 1.5) +
        S("M-8.6 0 C-3 1.4 3 1.4 8.6 0 C9.4 -5 9.6 -10 9.2 -14 C8.8 -17.4 5.6 -19.4 3.2 -21 L3 -25.6 L-3 -25.6 L-3.2 -21 C-5.6 -19.4 -8.8 -17.4 -9.2 -14 C-9.6 -10 -9.4 -5 -8.6 0 Z", "#a2601a", { band: "#5e3208", op: 0.88 }) +
        S("M-3.8 -25.2 L-3.6 -29.4 C-1.2 -30.2 1.2 -30.2 3.6 -29.4 L3.8 -25.2 C1.2 -24.6 -1.2 -24.6 -3.8 -25.2 Z", "#2d3436", { band: "#000", op: 0.9, w: 1.5, bw: 1.8 }) +
        L("M-1.8 -28.8 v3 M0 -29 v3 M1.8 -28.8 v3", 0.7, "#8a9496") +
        L("M-6.6 -14.6 C-7.4 -11 -7.4 -6 -6.8 -2.2 M-5.4 -17.4 C-4.2 -18.6 -3 -19.4 -2.2 -20", 1.4, "#ffe8c0") +
        S("M-6.4 -13 C-2 -12.2 2 -12.2 6.4 -13 L6.6 -3.6 C2 -2.8 -2 -2.8 -6.6 -3.6 Z", "#f2ede1", { band: false, op: 0.95, w: 1.3 }) +
        `<g transform="translate(0 -8.2)">${gravityLogoSVG(3.6)}</g>`;
    }
    case "garage": {
      // man cave: a big two-car garage with the roll-up door cracked open and
      // the light on inside (a beer fridge, some bottles), and a lit window up
      // in the gable.
      return S("M-20 0.5 L-20 -14 L0 -24 L20 -14 L20 0.5 C7 1.8 -7 1.8 -20 0.5 Z", "#8d99a6", { band: "#5f6b78" }) +
        L("M-19.6 -10.4 h4.2 M-19.6 -6.4 h4.2 M-19.6 -2.4 h4.2 M15.4 -10.4 h4.2 M15.4 -6.4 h4.2 M15.4 -2.4 h4.2 M-12.4 -17.4 h24.8", 0.8, "#5f6b78") +
        S("M-15.4 1.4 L-15.4 -12 L15.4 -12 L15.4 1.4 C5 2 -5 2 -15.4 1.4 Z", "#3b2a1c", { band: false, op: 0.95, w: 1.5 }) +
        `<path d="M-14.2 1.3 L-14.2 -3.6 L14.2 -3.6 L14.2 1.3 Z" style="${st({ fill: "#ffd76a", "fill-opacity": 0.9, stroke: "none" })}"/>` +
        S("M-11.6 1.2 L-11.6 -2.4 L-7.4 -2.4 L-7.4 1.2 Z", "#e74c3c", { band: false, op: 0.85, w: 1 }) +
        L("M3 -1.4 l0.6 2.2 M4.8 -1.6 l-0.4 2.4 M9.6 -2 v2.8", 1, "#7a4a24") +
        S("M-15.4 -12 L15.4 -12 L15.4 -3.8 L-15.4 -3.8 Z", "#f4f1e8", { band: "#b8b2a2", op: 0.95, w: 1.5, bw: 1.8 }) +
        L("M-15 -9.9 h30 M-15 -7.8 h30 M-15 -5.8 h30", 0.8, "#8e8878") + L("M-1.6 -4.8 h3.2", 1.2) +
        S("M-23.6 -13.2 L0 -27.4 L23.6 -13.2 L20.6 -11.6 L0 -23.6 L-20.6 -11.6 Z", "#4a4f57", { band: "#23262b", op: 0.92 }) +
        S("M-3 -20.6 L3 -20.6 L3 -16.2 L-3 -16.2 Z", "#ffd76a", { band: false, op: 0.95, w: 1.3 }) +
        L("M0 -20.6 v4.4 M-3 -18.4 h6", 0.8);
    }
    case "tractor": {
      // a green farm tractor facing the way the frog does: long hood and
      // exhaust stack up front, cab over a big yellow-hubbed rear wheel.
      const G = "#367c2b", GD = "#1f4d18", Y = "#ffde00", T = "#2d3436";
      return S("M-1.6 -10 L-1.6 -23.6 L12.4 -23.6 L12.4 -10 Z", G, { band: GD }) +
        S("M0.4 -21.8 L5.2 -21.8 L5.2 -14 L0.4 -14 Z M6.8 -21.8 L10.6 -21.8 L10.6 -14 L6.8 -14 Z", "#bfe3f2", { band: false, op: 0.9, w: 1.2 }) +
        S("M-3.4 -23.2 L14 -23.6 L14.2 -26.2 C8 -27.2 1.6 -27.2 -3.2 -26 Z", G, { band: GD, w: 1.6, bw: 1.8 }) +
        S("M-15.2 -5.8 L-15.6 -12.4 C-15.6 -13.8 -14.6 -14.4 -13 -14.4 L0.4 -14.6 L0.6 -5.6 C-5 -4.8 -10 -4.8 -15.2 -5.8 Z", G, { band: GD }) +
        L("M-14.6 -9.8 C-9 -10.2 -4 -10.2 0.2 -10", 1.5, Y) +
        L("M-14.2 -12.8 v5.6 M-12.6 -13.2 v6.2", 0.8, GD) +
        O("M-8.4 -14.4 L-8.6 -20.6", T, 1.6) +
        dot(6.8, -8.2, 8, T) + dot(6.8, -8.2, 4.4, Y) + dot(6.8, -8.2, 1.4, T) +
        L("M2.6 -15.4 l1 1.4 M12.4 -13.2 l-1.4 0.6 M11.8 -2.4 l-1.2 -0.8 M1.4 -2.8 l1.4 -0.4", 1.4, "#636e72") +
        dot(-10.2, -4.2, 4.2, T) + dot(-10.2, -4.2, 2.2, Y);
    }
    case "fox": {
      // silver fox: a short, neatly trimmed silver beard along the jaw with a
      // matching mustache over the mouth. Drawn in head coordinates (HAT_FIT
      // puts it at 0,0); the beard's top edge stops just under the mouth line
      // so the smile still shows.
      const beard = "M23.4 37.8 C22.4 41 23.2 44.4 25.6 47 Q27 49.8 29.8 49.6 Q31.8 52.4 35 51.4 Q37.6 53.4 40.6 51.8 Q43.6 53 46 50.4 Q49.2 50.6 50.6 47.6 Q54 46.2 53.8 43 C54.6 41.4 54.2 39.8 53.4 38.8 C51 40.6 49 41.6 47 41.9 C39 44 31 43.8 25.4 40.8 Z";
      const stache = "M22.8 38.6 C23 35.4 26.4 33.4 30.6 34.4 C34.4 33.2 38.8 34.2 41 37.4 C40.4 38.6 38.8 38.8 37.6 38 C35.4 37.4 33 37 30.8 36.8 C28.4 37.6 26 39.2 22.8 38.6 Z";
      return S(beard, "#c9ced3", { band: "#7d868e", op: 0.95, w: 1.6, bw: 2.2 }) +
        L("M26.4 42.8 C26.6 44.6 27.4 46.2 28.6 47.4 M30.4 44.2 C30.6 46.2 31.6 48 33 49.2 M35 45 C35.2 47 36 48.8 37.4 50 M39.8 45 C40 47 40.6 48.6 41.6 49.8 M44.4 44.2 C44.8 45.8 45.4 47.2 46.4 48.2 M48.6 42.8 C49.2 44.2 49.8 45.2 50.8 46", 0.9, "#6b747c") +
        L("M28.2 45.6 C29 47 30 48 31.2 48.6 M37.4 46.6 C38 48.2 38.8 49.4 39.8 50.2 M46.6 43.6 C47.2 44.8 47.8 45.8 48.6 46.6", 1.1, "#ffffff") +
        S(stache, "#e4e7ea", { band: "#8a939b", op: 0.95, w: 1.5, bw: 1.8 }) +
        L("M25.6 37 C26.6 36 27.8 35.4 29.2 35.2 M32.6 35.4 C34.6 35.2 36.6 35.8 38.2 37", 0.8, "#6b747c") +
        L("M26 35.6 C27.4 34.8 28.8 34.6 30 34.8", 1, "#ffffff");
    }
    case "floor": {
      // floor guy: a claw hammer standing on its handle, rubber grip at the
      // bottom, striking face to the front and the claw curling back.
      const W = "#c8873f", WD = "#8a5522", M = "#aeb6bd", MD = "#5d666e";
      return S("M-1.9 0 C-0.6 0.4 0.6 0.4 1.9 0 L1.5 -20.4 L-1.5 -20.4 Z", W, { band: WD, w: 1.6, bw: 1.8 }) +
        L("M-0.4 -3 C-0.2 -8 -0.6 -13 -0.2 -18", 0.7, WD) +
        S("M-2.3 0.2 C-0.8 0.8 0.8 0.8 2.3 0.2 L2 -6.6 L-2 -6.6 Z", "#2d3436", { band: "#e67e22", w: 1.5, bw: 1.4 }) +
        S("M2 -25.8 C7.4 -26.4 11.6 -24.4 13.6 -20 L11.2 -19.6 C10 -21.8 7.6 -23 5 -23 L2 -22.8 Z", M, { band: MD, w: 1.6, bw: 1.8 }) +
        L("M5.6 -24 C8.4 -23.8 10.8 -22.4 12.2 -20", 0.8, MD) +
        S("M-10.6 -26.4 L-3 -26.6 L-2.6 -27.6 L2.6 -27.6 L2.8 -18.8 L-2.6 -18.8 L-3 -19.8 L-10.6 -20 Z", M, { band: MD, w: 1.7 }) +
        S("M-12.2 -27.2 L-10.4 -27.2 L-10.4 -19.2 L-12.2 -19.2 Z", "#d7dde2", { band: false, op: 0.95, w: 1.4 }) +
        L("M-9 -25 L-4 -25.2 M-1.4 -26.2 L1.2 -26.2", 1.2, "#ffffff");
    }
    case "gamer": {
      // long grey hair: soft waves falling well past the back of the head to
      // the shoulders, and a side-swept fringe up front. Behind the eyes.
      const back = "M-5 -13 C6 -13.8 16 -10.8 20.8 -4.8 C23.6 -1 25.8 4 24.6 8.6 C23.6 12.6 26.8 15.6 25.8 19.8 C25 23.4 28.4 26 26.6 29.6 C24.4 31.6 21.6 30.4 20 32 C17.6 33.4 15 31.6 13 32.4 C10.6 33 9.4 30.6 10.8 27.6 C12.6 24 10 20.4 11.6 16.6 C13 13 10.4 10 11 7 C11 4.4 10 2.6 7.6 1.4 C2 0.3 -4 0.1 -8.5 0.6 L-6.5 -6 Z";
      const front = "M-5.6 -13 C-12.8 -13.2 -19 -9.6 -21 -3.6 C-21.8 -0.8 -21.6 2.4 -20.4 5.2 C-19.4 1.6 -17.6 -0.6 -15.6 -1.4 C-14 -0.2 -12.4 -1.6 -12.2 -3.8 C-9 -5 -6.6 -8 -5.6 -13 Z";
      return S(back, "#bfc4c9", { band: "#7d868e", op: 0.95, w: 1.7 }) +
        L("M-2 -9.6 C5 -10.6 12 -9 16.6 -5 M14.4 2 C16 6 13.4 10 15 14 C16.6 18 13.6 22 15.2 26 C16 28 15 30 15 31 M18.4 0 C20.4 5 17.6 9 19.4 14 C21 18.4 18 22.6 19.8 27 C20.4 28.6 20 29.8 20.6 30.6 M22 3 C23.4 7 21.2 11 22.8 15 C24.2 18.6 22 22 23.8 26 C24.2 27.4 24 28.6 24.4 29.6", 1.1, "#5d666e") +
        S(front, "#dde1e4", { band: "#8a939b", op: 0.95, w: 1.7 }) +
        L("M-8.4 -11.6 C-13 -11 -16.8 -8.2 -18.6 -4 M-8 -8.6 C-11.6 -7.8 -14.8 -5.8 -16.8 -2.6", 1.1, "#6b747c") +
        L("M2 -11.4 C7 -11.4 11.5 -10 14.6 -7.6 M22.4 6 C23 10 22.6 14 23.4 18 M16.4 8 C17 12 16.4 16 17.2 20", 1.4, "#ffffff");
    }
    case "brewer": {
      // a wooden beer barrel standing on end: bulging staves, two iron hoops
      // near each end, a bung on the side and a brass tap out the front.
      const W = "#b5763a", WD = "#7a4a1e", H = "#4a4f57";
      const body = "M-8.8 0.2 C-3 1.4 3 1.4 8.8 0.2 C11.6 -7 11.6 -17 8.8 -24.2 C3 -25.4 -3 -25.4 -8.8 -24.2 C-11.6 -17 -11.6 -7 -8.8 0.2 Z";
      const hoop = (y, k) => `M${-10.2 * k} ${y} C${-3.4 * k} ${y + 1.4} ${3.4 * k} ${y + 1.4} ${10.2 * k} ${y}`;
      return S(body, W, { band: WD, op: 0.85 }) +
        L("M-4.6 0.8 C-6.2 -7 -6.2 -17 -4.6 -24.8 M0 1.1 C0 -7 0 -17 0 -25.1 M4.6 0.8 C6.2 -7 6.2 -17 4.6 -24.8", 0.9, WD) +
        S("M-8.8 -24.2 C-3 -25.4 3 -25.4 8.8 -24.2 C3 -22.8 -3 -22.8 -8.8 -24.2 Z", "#d39a5c", { band: false, op: 0.9, w: 1.3 }) +
        L(hoop(-3.6, 0.98), 2.4, H) + L(hoop(-6.4, 1.04), 2.4, H) + L(hoop(-18.2, 1.04), 2.4, H) + L(hoop(-21, 0.98), 2.4, H) +
        L("M-6 -17 C-2 -16.6 2 -16.6 6 -17", 0.6, "#8a9496") +
        L("M-7.6 -9.6 C-8.2 -12.4 -8.2 -14.8 -7.6 -17", 1.4, "#e8b47a") +
        dot(5.6, -12.4, 1.4, "#6b3f17") +
        S("M-10.6 -13.6 L-14.4 -13.6 L-14.4 -11.2 L-10.6 -11.2 Z", "#e0b040", { band: false, op: 0.95, w: 1.2 }) +
        S("M-15.6 -14.8 L-13.2 -14.8 L-13.2 -9 L-15.6 -9 Z", "#e0b040", { band: false, op: 0.95, w: 1.2 }) +
        L("M-14.4 -14.8 L-14.4 -17.6 L-12 -17.6", 1.4, "#2d3436");
    }
    case "docs": {
      // tech writer: a dog-eared page of documentation standing on the head,
      // a heading, body text, a dark code block and a pencil tucked behind it.
      const page = "M-10.4 0.4 C-4 1.2 4 1.2 10.4 0.4 L10.8 -21.6 L4.6 -28 L-10.8 -27.6 Z";
      return O("M7.4 -2.4 L15.6 -30.4", "#f6c445", 1.6) +
        S("M14.6 -30 L16.6 -30.8 L17.8 -34.6 Z", "#f2d2a9", { band: false, op: 0.95, w: 1 }) +
        S(page, "#ffffff", { band: "#9aa2a9", op: 0.9 }) +
        S("M4.6 -28 L4.6 -21.8 L10.8 -21.6 Z", "#dfe4e8", { band: false, op: 0.95, w: 1.3 }) +
        L("M-7.6 -23.6 h8.6", 2, "#3498db") +
        L("M-7.6 -19.6 h14.6 M-7.6 -16.6 h12 M-7.6 -4.4 h14.6 M-7.6 -1.6 h9", 0.9, "#6b747c") +
        S("M-8 -13.6 L7.8 -13.6 L7.8 -6.8 L-8 -6.8 Z", "#2d3436", { band: false, op: 0.95, w: 1.1 }) +
        L("M-5.6 -11.6 l-1.4 1.4 l1.4 1.4 M-2.6 -11.2 h5.4 M-2.6 -8.8 h3.4", 0.8, "#7bed9f");
    }
    case "nurse": {
      // a traditional starched white nurse's cap: folded-back wings up top, a
      // turned-up band along the brim and a red cross in front.
      return S("M-13 -9.4 L-16.4 -14.6 L-8 -12.8 Z M13 -9.4 L16.4 -14.6 L8 -12.8 Z", "#e6ebef", { band: "#aab3ba", op: 0.95, w: 1.5, bw: 1.8 }) +
        S("M-15.6 0.4 L-12.4 -12.6 C-4 -14.2 4 -14.2 12.4 -12.6 L15.6 0.4 C5 -1.4 -5 -1.4 -15.6 0.4 Z", "#ffffff", { band: "#aab3ba", op: 0.9 }) +
        S("M-15.2 -1.2 L-14.4 -4.8 C-5 -6.4 5 -6.4 14.4 -4.8 L15.2 -1.2 C5 -2.8 -5 -2.8 -15.2 -1.2 Z", "#f2f5f7", { band: false, op: 0.95, w: 1.3 }) +
        S("M-1.6 -12 h3.2 v2.6 h2.6 v3.2 h-2.6 v2.4 h-3.2 v-2.4 h-2.6 v-3.2 h2.6 Z", "#e74c3c", { band: false, op: 0.95, w: 1 }) +
        L("M-9.6 -11 C-4 -12 4 -12 9.6 -11", 1.2, "#ffffff");
    }
    case "golfer": {
      // a big driver balanced upright on its grip, the clubhead up top in
      // profile with its toe pointing back, and a ball sitting up on a tee.
      return O("M3.4 -6 L10.6 -25.4", "#c3c9ce", 1.6) +
        O("M1.4 -0.4 L4.2 -8.2", "#2d3436", 2.8) +
        L("M1.8 -2.6 l1.6 0.6 M2.6 -4.8 l1.6 0.6", 0.7, "#636e72") +
        S("M9.6 -24.4 C8.6 -29.4 12.4 -33.8 18.4 -33.8 C23.4 -33.8 26 -31 25.4 -27.8 C24.8 -24.8 20.4 -23.4 15 -23.6 C12.6 -23.6 10.8 -23.8 9.6 -24.4 Z", "#2d3436", { band: "#000", op: 0.9 }) +
        S("M9.6 -24.4 C9.2 -27 9.8 -29.4 11.2 -31.2 L12.4 -24 Z", "#b8c0c8", { band: false, op: 0.9, w: 1 }) +
        L("M13.4 -31.4 C17 -33 21.4 -32.8 23.8 -30.6", 1.3, "#8a9496") +
        O("M-12.4 0 L-12.4 -4.6", "#f6c445", 1) +
        dot(-12.4, -7.2, 2.8, "#ffffff") + dot(-13.2, -8, 0.4, "#b8c0c8") + dot(-11.6, -6.6, 0.4, "#b8c0c8");
    }
    case "host": {
      // trivia host: a handheld stage mic standing on its tail, a silver mesh
      // ball on a black body with a red on/off band, cord curling off behind.
      const ball = "M-6.6 -22 C-6.6 -27.4 -3.6 -30.4 0 -30.4 C3.6 -30.4 6.6 -27.4 6.6 -22 Z";
      return L("M1.2 0 C6 1.4 10.4 -0.4 11.4 -3.6 C12.4 -7 9 -8.6 8.4 -6 C7.8 -3.6 12 -1.6 16.4 -3", 1.4, "#2d3436") +
        S("M-2.2 0.2 C-0.8 0.6 0.8 0.6 2.2 0.2 L4.4 -20.2 L-4.4 -20.2 Z", "#2d3436", { band: "#000", op: 0.9 }) +
        S("M-3.6 -13.4 L3.6 -13.4 L3.4 -11.4 L-3.4 -11.4 Z", "#e74c3c", { band: false, op: 0.95, w: 1 }) +
        S("M-5 -22.2 L5 -22.2 L4.6 -19.8 L-4.6 -19.8 Z", "#b8c0c8", { band: false, op: 0.95, w: 1.3 }) +
        S(ball, "#c3c9ce", { band: "#7d868e", op: 0.92 }) +
        L("M-5.4 -25.6 h10.8 M-4 -28.6 h8 M-3 -22.4 C-3.6 -25.4 -3 -28.4 -1.4 -30 M1.4 -22.4 C1.8 -25.4 1.6 -28.4 0.8 -30.2 M4.6 -22.4 C4.8 -24.6 4.4 -26.8 3.4 -28.8", 0.7, "#5d666e") +
        L("M-4.4 -26.4 C-3.6 -28.4 -2 -29.4 -0.6 -29.6", 1.3, "#ffffff") +
        L("M-2.4 -17.6 C-2.4 -10 -1.6 -5 -1 -1.8", 1, "#636e72");
    }
    case "producer": {
      // producer: an old-school film reel standing on its edge, five round
      // cut-outs around the hub, and a strip of film curling off the front.
      const strip = "M-3.6 -3.4 C-8.4 -2.6 -11.6 -4.6 -13 -8.4 C-14 -11.4 -16.8 -12.4 -19 -11 L-20.6 -14.4 C-16.6 -16.8 -11.8 -15.2 -10 -10.8 C-8.8 -7.8 -6.4 -6.6 -3.6 -7.4 Z";
      return S(strip, "#3d3d40", { band: "#000", op: 0.92, w: 1.5, bw: 1.8 }) +
        L("M-5.6 -6.4 v0 M-8.2 -6.2 v0 M-10.6 -8.2 v0 M-12.2 -11.2 v0 M-14.4 -13.6 v0 M-17.2 -14 v0", 1.3, "#f2ede1") +
        dot(3.4, -13, 12.4, "#4a4f57") + dot(3.4, -13, 10.6, "#6b737c") +
        '<circle cx="3.40" cy="-19.20" r="2.6" style="fill:#f2ede1;stroke:#1f1a17;stroke-width:1.1"/><circle cx="9.30" cy="-14.92" r="2.6" style="fill:#f2ede1;stroke:#1f1a17;stroke-width:1.1"/><circle cx="7.04" cy="-7.98" r="2.6" style="fill:#f2ede1;stroke:#1f1a17;stroke-width:1.1"/><circle cx="-0.24" cy="-7.98" r="2.6" style="fill:#f2ede1;stroke:#1f1a17;stroke-width:1.1"/><circle cx="-2.50" cy="-14.92" r="2.6" style="fill:#f2ede1;stroke:#1f1a17;stroke-width:1.1"/>' +
        dot(3.4, -13, 1.8, "#c3c9ce") +
        L("M-5.4 -20.6 C-3 -23.4 0.6 -24.8 4 -24.6", 1.4, "#b8c0c8");
    }
    case "teacher": {
      // Miss Teacher: curly brown hair with blond highlights, pinned up into
      // a big curly bun on top of the head, with a loose corkscrew tendril
      // at the temple and one at the nape. Behind the eyes.
      const cap = "M-20.6 -0.6 C-24 -3 -23.4 -7 -20.6 -8.4 C-21.8 -12 -18.4 -14.8 -15 -13.6 C-13.4 -17 -8.4 -18.2 -5.2 -16 C-2.4 -18.6 3 -18.6 5.2 -15.8 C8.6 -17.4 13.4 -15.6 14 -12.4 C18 -12.4 20.8 -9.4 20 -6.2 C23.8 -4.8 24.2 -0.6 22 1.6 C21.6 3.6 19.4 4.2 17.8 3 C15.8 1.4 13 0.4 9.4 -0.2 C3 -1.4 -3.6 -1.4 -8.6 -0.8 C-10.6 -3 -14.4 -3 -15.8 -0.8 C-17.4 -2 -19.6 -1.8 -20.6 -0.6 Z";
      // the bun: a scalloped ball of curls
      const bx = 4, by = -21.6, br = 8.2, n = 11;
      let bun = "";
      for (let i = 0; i < n; i++) {
        const a0 = (i / n) * Math.PI * 2, a1 = ((i + 1) / n) * Math.PI * 2, am = (a0 + a1) / 2;
        const p = (a, k) => `${(bx + k * Math.cos(a)).toFixed(2)} ${(by + k * Math.sin(a)).toFixed(2)}`;
        bun += (i ? " " : `M${p(a0, br)}`) + ` Q${p(am, br * 1.32)} ${p(a1, br)}`;
      }
      bun += " Z";
      // a loose open curl: a little more than three-quarters of a loop
      const loop = ([x, y, r], c, w) => L(`M${x - r} ${y + r * 0.3} A${r} ${r} 0 1 1 ${x + r * 0.2} ${y + r}`, w, c);
      const spring = (x, y) => `M${x} ${y} c-2.4 0.8 -2.4 3.2 0 3.4 c2.4 0.2 2.4 2.8 0 3.2`;
      const dark = [[-17.4, -7, 2.6], [-11, -10.6, 2.8], [-3.4, -12.4, 2.6], [11, -10, 2.6], [17, -5.6, 2.4],
        [-12.4, -5.2, 2.4], [-4.4, -7, 2.6], [3.6, -6.8, 2.6], [11, -4.6, 2.4], [17.6, -1.4, 2],
        [0, -24.6, 2.8], [7.6, -25, 2.6], [-0.8, -18, 2.6], [7.8, -18, 2.6], [4, -29.2, 2]];
      const blond = [[-7.6, -9.6, 2.2], [5.4, -10.4, 2], [0, -4, 2], [3.8, -21.4, 2.4], [10.4, -21.6, 2], [-2.6, -21.6, 2]];
      return O(spring(-20.6, -1.6), "#94582c", 1.6) + O(spring(20.6, 1.4), "#94582c", 1.6) +
        S(cap, "#94582c", { band: "#5a3214", op: 0.92, w: 1.7 }) +
        S(bun, "#94582c", { band: "#5a3214", op: 0.92, w: 1.7 }) +
        dark.map((c) => loop(c, "#4a2410", 1.1)).join("") +
        blond.map((c) => loop(c, "#e2b45c", 1.7)).join("") +
        L("M-12.6 -12 C-10.4 -13.8 -8 -13.8 -6.2 -12.8 M-1.4 -27.6 C0.6 -29.6 3.4 -30.4 5.8 -30", 1.2, "#fff1c4");
    }
    case "cheer": {
      // cheerleader: straight dark hair pulled back tight into a high ponytail on the crown,
      // the tail bouncing up and back over the head, and a big red cheer bow
      // with white trim and ribbon tails at the tie. Behind the eyes.
      const cap = "M-19.8 2.4 C-21.2 -4 -17 -11.8 -6 -13 C6 -13.8 15.6 -11 19.6 -6 C21.4 -3.6 21.8 -0.4 21.2 2.6 L18.8 1.4 C16 0.6 12.6 0.4 9 0.5 C3 0.3 -3 0.2 -8 0.6 C-12 -0.4 -15.8 0.4 -18 3.6 Z";
      const tail = "M5.6 -15.6 C9 -25 19 -29.4 26.6 -25 C33 -21.4 34.6 -13 32.4 -5 C31.4 -1.4 29.4 1.6 27 3.4 C28 -1.6 27.6 -7 25.4 -11.4 C23.2 -15.6 18.4 -17 13.6 -15 C11 -14 8.6 -14 5.6 -15.6 Z";
      const R = "#e8283c", RD = "#9e1626";
      const loopL = "M3 -17.8 C-1 -22.6 -7.4 -24 -9.2 -19.8 C-10.6 -16.2 -6.4 -13.2 3 -15 Z";
      const loopR = "M10 -17.8 C14 -22.6 20.4 -24 22.2 -19.8 C23.6 -16.2 19.4 -13.2 10 -15 Z";
      return S(tail, "#2e2826", { band: "#0f0c0b", op: 0.95, w: 1.7 }) +
        L("M10.4 -21.4 C16 -26 24 -25.8 28.4 -20.6 C31.6 -16.6 31.6 -10 29.6 -4 M14 -18.4 C19 -21.4 24.6 -19.6 26.8 -14.6 C28 -11.6 28.2 -7.8 27.6 -4.4", 1.1, "#000000") +
        L("M13 -24.4 C18 -27.6 24.4 -27 28.2 -23.4", 1.4, "#6e6561") +
        S(cap, "#2e2826", { band: "#0f0c0b", op: 0.95, w: 1.7 }) +
        // combed up and back toward the high tie
        L("M-16.6 -5.6 C-10 -10.4 -2 -12.6 5 -13.6 M-15.4 -1.6 C-8 -6.6 0 -9.6 6.4 -11.6 M17.8 -5.2 C14 -9 10.4 -11.4 7.6 -12.6", 1.1, "#000000") +
        L("M-12 -9.4 C-7.4 -11.8 -2.4 -12.8 2.4 -13.2", 1.4, "#6e6561") +
        // the bow: ribbon tails, two big loops and the knot
        S("M5.4 -15.6 L1.2 -6.4 L4 -7.4 L5.4 -4.6 L7.4 -15 Z M7.6 -15.6 L11.4 -6.8 L8.6 -7.6 L7.2 -4.8 L5.6 -15 Z", R, { band: RD, op: 0.92, w: 1.4, bw: 1.8 }) +
        S(loopL, R, { band: RD, op: 0.92, w: 1.6 }) + S(loopR, R, { band: RD, op: 0.92, w: 1.6 }) +
        L("M1.6 -17.2 C-1.6 -20.4 -5.8 -21.4 -7.2 -19 M11.4 -17.2 C14.6 -20.4 18.8 -21.4 20.2 -19", 1.3, "#ffffff") +
        S("M4 -18.6 C5.6 -19.4 7.4 -19.4 9 -18.6 L9 -14.4 C7.4 -13.6 5.6 -13.6 4 -14.4 Z", R, { band: RD, op: 0.95, w: 1.5, bw: 1.6 }) +
        L("M5.4 -17.8 L5.4 -15.2", 1, "#ffffff");
    }
    case "lumberjill": {
      // lumberjill: a red-and-black buffalo-plaid trapper hat with a cream
      // fleece brim, over a long blonde braid down the back.
      const R = "#e03a2c", B = "#1f1a17";
      const cx = 0, cy = -1, rx = 14.4, ry = 16.4;
      const top = (x) => cy - ry * Math.sqrt(Math.max(0, 1 - ((x - cx) / rx) ** 2));
      const half = (y) => rx * Math.sqrt(Math.max(0, 1 - ((y - cy) / ry) ** 2));
      let check = "";
      for (let x = -12; x < 12; x += 8) {
        const t = Math.max(top(x), top(x + 4));
        check += `M${x} ${t.toFixed(1)} L${x + 4} ${t.toFixed(1)} L${x + 4} -1 L${x} -1 Z `;
      }
      for (let y = -14; y < -2; y += 8) {
        const h = Math.min(half(y), half(y + 4));
        check += `M${(-h).toFixed(1)} ${y} L${h.toFixed(1)} ${y} L${h.toFixed(1)} ${y + 4} L${(-h).toFixed(1)} ${y + 4} Z `;
      }
      const dome = "M-14.4 -1 C-15.4 -11 -9 -17.4 0 -17.4 C9 -17.4 15.4 -11 14.4 -1 Z";
      let braid = "";
      for (let i = 0; i < 6; i++) braid += S(`M${19 + i * 0.9} ${-1 + i * 4.6} C${23 + i * 0.9} ${-1.4 + i * 4.6} ${24.4 + i * 0.9} ${2.4 + i * 4.6} ${21.6 + i * 0.9} ${4.4 + i * 4.6} C${19 + i * 0.9} ${5 + i * 4.6} ${17 + i * 0.9} ${2 + i * 4.6} ${19 + i * 0.9} ${-1 + i * 4.6} Z`, "#f2c14e", { band: "#b8862a", op: 0.95, w: 1.4, bw: 1.6 });
      return braid +
        S("M22.4 26.6 C24.6 26.2 25.8 27.4 25.2 28.8 C24.4 30 22.6 30 22 28.6 Z", "#d63031", { band: false, op: 0.95, w: 1.2 }) +
        S(dome, R, { band: "#8e1f14", op: 0.95 }) +
        `<path d="${check}" style="${st({ fill: B, "fill-opacity": 0.55, stroke: "none" })}"/>` +
        L(dome, 1.9) +
        S("M-16 -3.6 C-6 -5.2 6 -5.2 16 -3.6 L15.6 1.6 C6 0.2 -6 0.2 -15.6 1.6 Z", "#f2e6cf", { band: "#c9b48e", op: 0.95, w: 1.7 }) +
        L("M-12 -2.6 l1 2.2 M-7 -3.4 l0.8 2.4 M-2 -3.8 l0.6 2.6 M3 -3.8 l0.4 2.6 M8 -3.4 l0.2 2.4 M12.6 -2.8 l0 2.2", 0.8, "#c9b48e") +
        L("M-9 -13.4 C-6 -15.6 -2.6 -16.6 1 -16.6", 1.3, "#ffffff99");
    }
    default:
      return "";
  }
}
