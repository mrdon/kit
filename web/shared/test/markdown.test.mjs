// Markdown that a model wrote must not make the browser call another site.
import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, readdirSync, rmSync } from 'node:fs';
import path from 'node:path';
import { after, test } from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { build } from 'esbuild';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';

const shared = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const web = path.dirname(shared);
const out = mkdtempSync(path.join(shared, '.test-'));
after(() => rmSync(out, { recursive: true, force: true }));

await build({
  entryPoints: [path.join(shared, 'src/chat/Markdown.tsx')],
  outfile: path.join(out, 'markdown.mjs'),
  bundle: true, packages: 'external', format: 'esm', jsx: 'automatic', logLevel: 'error',
});
const { default: Markdown, isOwnImage } = await import(pathToFileURL(path.join(out, 'markdown.mjs')));

globalThis.window = { location: { origin: 'https://kit.example' } };
const render = (md) => renderToStaticMarkup(createElement(Markdown, null, md));

test('an image from another site is named, not loaded', () => {
  for (const md of [
    '![logo](https://evil.example/p.png?d=123456)',
    '![logo](//evil.example/p.png?d=123456)',
    '![logo][x]\n\n[x]: https://evil.example/p.png?d=123456',
    '<img src="https://evil.example/p.png?d=123456">',
    '[![logo](https://evil.example/p.png?d=123456)](https://ok.example)',
  ]) {
    assert.doesNotMatch(render(md), /<img/, md);
  }
  assert.match(render('![logo](https://evil.example/p.png)'), /image not shown: logo/);
});

test("Kit's own images and ordinary markdown still render", () => {
  assert.match(render('![poster](/acme/apps/x.png)'), /<img src="\/acme\/apps\/x.png"/);
  assert.match(render('**bold** and ~~gone~~'), /<strong>bold<\/strong> and <del>gone<\/del>/);
});

test('isOwnImage resolves a URL as a browser does', () => {
  const o = 'https://kit.example';
  assert.ok(isOwnImage('/a.png', o));
  for (const s of ['//evil.example/a', '/\\evil.example/a', 'https://kit.example.evil/a', 'https://kit.example@evil.example/a', '', undefined]) {
    assert.ok(!isOwnImage(s, o), String(s));
  }
});

test('nothing else renders markdown', () => {
  const bad = [];
  for (const dir of ['app/src', 'console/src', 'shared/src']) {
    for (const f of readdirSync(path.join(web, dir), { recursive: true })) {
      if (!/\.tsx?$/.test(f) || f.endsWith('Markdown.tsx')) continue;
      if (readFileSync(path.join(web, dir, f), 'utf8').includes("'react-markdown'")) bad.push(`${dir}/${f}`);
    }
  }
  assert.deepEqual(bad, []);
});
