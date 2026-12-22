# Viewport

Gravity Brewing's new design language, for posters, menus, table cards and social posts.

**Status: draft, December 2026. Not in use yet.** It is meant to replace the current brand guide. Kit's poster generator, menus and website still follow the old one.

## The idea

**The content is the view. The design is the frame.**

- **Cool frame, warm view.** Blue, navy and silver stay in the background. Beer, people and the logo bring the warmth.
- **Quiet frame.** Simple enough that a person could have made it by hand.
- **A hint of 1990s sci-fi.** It comes from the headline font and soft gradients, not from rockets, stars or fake control panels.
- **Same parts, new arrangement.** Font, colors and logo tie the pieces together. Layouts should change.
- **When in doubt, remove something.**

## Color

| Use | Color |
|---|---|
| Panel gradient, top to bottom | `#1f5296` to `#0d1e38` |
| Brighter poster gradient | `#3a7cc2`, `#245a99`, `#12335f` |
| Screen menu background | `#133563`, `#112b52`, `#0d1e38` |
| Silver gradient | `#ffffff`, `#eef2f5`, `#d3dce4` |
| Text on dark | `#eff2f4`; secondary `#bccddd`; headings `#b9d6ee` |
| Text on light | `#0d1e38`; secondary `#43566c`; headings `#1f5a9c` |
| Rules | `#4f8fce` |
| Gold | `#ffc247` |

- Gradients are soft, run top to bottom and stay in one color family.
- Gold marks only the one or two things people must notice: a new beer, happy hour, a closure. Text on gold is navy.
- Small text needs strong contrast: near-white on navy, or navy on white or pale silver.

## Gradients and scan lines

Three ways to join a panel, a photo and text:

1. **Panel gradient.** Every large panel has one, light at the top and dark at the bottom. Three stops work best on tall panels, such as `#1f5296`, `#143a70` at 45%, `#0d1e38`.
2. **Photo fade.** When text sits on a full-page photo, lay navy (`#0d1e38`) over the photo's top and bottom, about 80% to 100% solid at the edges and fully clear across the middle. The photo keeps its real color where people look.
3. **Scan line fade.** The photo gives way to the panel in thin horizontal lines, like an old screen. It is a gradient made of lines.

How to make the scan line fade, on a poster 1080 pixels wide:

- One line every 10 pixels, over the last 110 pixels of the photo.
- The lines start hair-thin inside the photo and thicken evenly until they are solid at the edge.
- The lines are exactly the color of the panel where the two meet, so there is no visible seam.
- Lines are always horizontal and crisp. No blur, glow or flicker, and never over the whole photo.

It is optional: one poster in three or so, one edge per photo, and never over a face or text. Skip it on menus and table cards.

Lay this over the bottom edge of a photo, with `fill` set to the panel's top color. Flip it for a top edge.

```svg
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1080 110" fill="#1b4b8b">
  <rect y="9.6" width="1080" height="0.9"/>
  <rect y="19.1" width="1080" height="1.8"/>
  <rect y="28.6" width="1080" height="2.7"/>
  <rect y="38.2" width="1080" height="3.6"/>
  <rect y="47.8" width="1080" height="4.5"/>
  <rect y="57.2" width="1080" height="5.5"/>
  <rect y="66.8" width="1080" height="6.4"/>
  <rect y="76.3" width="1080" height="7.3"/>
  <rect y="85.9" width="1080" height="8.2"/>
  <rect y="95.5" width="1080" height="9.1"/>
  <rect y="105.0" width="1080" height="10.0"/>
</svg>
```

## Type

**Gravity Title** (`fonts/gravity-title.ttf`) is for a few big words: poster titles, section headings, days of the week. Never use it for sentences, beer names in a list or prices.

- Set it at normal weight (`font-weight: 400`). It is already bold, and browsers may fake a heavier version.
- Use upper and lower case, not all capitals.
- Add 2 to 4% letter spacing on screens read from a distance.

**[Saira](https://fonts.google.com/specimen/Saira)** is for everything people read through: names, prices, details. Use 600 for names and prices and 400 for details.

```css
@font-face { font-family: "Gravity Title"; src: url("fonts/gravity-title.ttf"); font-weight: 400; }
h1, h2 { font-family: "Gravity Title", sans-serif; font-weight: 400; }
body   { font-family: "Saira", sans-serif; }
```

## Logo

- Always present, never redrawn, recolored or distorted.
- White version on dark, color version on light.
- On posters, keep it large and the same size across a set.
- When a partner hosts, their logo is featured prominently.

## Photos

- Real photos only. No AI-generated images. Cropping and brightness changes are fine.
- Use a photo when it is the reason to look, as on a poster or for a featured beer. If people came to read a list, leave it out.

## By format

- **Posters:** one idea, a big title, real photos, the time, and a line or two of detail. Change the layout from one event to the next.
- **Screen menu:** readability comes first. No title bar. Beer names are the largest text in the list, with prices lined up on the right. One side panel holds the featured item, clock and logo.
- **Printed menu:** white page to save ink, with a blue band on top. Keep the full descriptions. One featured beer with a photo.
- **Table card:** the week's events, not the beer list. No photo. Make the text as large as it will go.

## Example

[`example/poster.html`](example/poster.html) is a sample poster to open in a browser or copy. It shows the headline font, panel gradient, scan line fade, photo and logo together. The event is made up. It is one layout, not the layout.

## Avoid

- Filling every gap, or shrinking text to fit more in
- Glows, neon, purple gradients, rows of icons, badges
- Space clichés and literal gravity jokes in the artwork
- 1980s computer lettering
- A set of posters that all share one layout

## About the font

Gravity Title is a modified version of [Zen Dots](https://github.com/googlefonts/zen-dots): narrower and heavier, with several letters redrawn. The "W", "w" and "U" borrow the deep curve of the hop drop in the logo. Keep that accent to those letters.

It is licensed under the SIL Open Font License. Include `fonts/OFL.txt` whenever you share the font file. The font can't be sold on its own.

Known gaps: "Ò" and "Ó" still have the original font's bar through the middle.

## Before we adopt it

- Print a poster, menu and table card at real size.
- Check the screen menu on the taproom TV from the back of the room.
- Move small poster text to Saira. The first drafts used Barlow.
- Update Kit's brand guide, poster templates and menus together.
