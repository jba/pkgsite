// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This script draws the pages. See render.go for the data.
//
// The fragment of the URL says what to show. It has only letters, digits and hyphens:
// #net-http is the package net/http, #net-http-server-go is its file server.go, and
// #net-http-server-go-L10 is line 10 of that file.

'use strict';

const $ = id => document.getElementById(id);
const main = $('main');

let index; // the data in index.js
const files = []; // all files, with their package and slug
const slugs = new Map(); // from slug to a package or file
const packs = new Map(); // from number to {promise, resolve}

const esc = s =>
  s.replace(/[&<>"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);

function addSlug(path, x) {
  const base = path.replace(/[^A-Za-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'root';
  x.slug = base;
  for (let i = 2; slugs.has(x.slug); i++) x.slug = base + '-' + i;
  slugs.set(x.slug, x);
}

// Index.js calls this.
function drfIndex(data) {
  index = data;
  index.pkgs.forEach((p, i) => {
    p.index = i;
    addSlug(p.path, p);
    for (const f of p.files) {
      f.pkg = p;
      f.index = files.length;
      files.push(f);
      addSlug(p.path + '/' + f.name, f);
      p.marks = (p.marks || 0) + (f.marks || 0);
    }
  });
  show();
}

// Each pack calls this.
function drfPack(n, data) {
  packs.get(n).resolve(data);
}

function loadPack(n) {
  let p = packs.get(n);
  if (!p) {
    p = {};
    p.promise = new Promise((resolve, reject) => {
      p.resolve = resolve;
      const s = document.createElement('script');
      s.src = `packs/${n}.js`;
      s.onerror = () => {
        packs.delete(n);
        reject(new Error(`can't load ${s.src}`));
      };
      document.head.append(s);
    });
    packs.set(n, p);
  }
  return p.promise;
}

let shown; // the package, file or 'home' on the page now
let current = ''; // the fragment on the page now
let clicked = false; // whether a click changed the fragment, and not Back or Forward
const scrolls = new Map(); // from fragment to scroll position

if ('scrollRestoration' in history) history.scrollRestoration = 'manual';
addEventListener('click', e => {
  const a = e.target.closest('a[href^="#"]');
  clicked = !!a && a.getAttribute('href') !== (location.hash || '#');
});
addEventListener('scroll', () => scrolls.set(current, scrollY), { passive: true });
addEventListener('hashchange', show);

async function show() {
  if (!index) return;
  const hash = location.hash.slice(1);
  const back = clicked ? undefined : scrolls.get(hash);
  clicked = false;
  const [, slug, line] = hash.match(/^(.*?)(?:-L(\d+))?$/);
  const x = slugs.get(slug) || 'home';
  if (x !== shown) {
    let draw = drawHome;
    try {
      if (x.files) {
        const data = (await loadPack(x.pack)).pkgs[x.index];
        draw = () => drawPackage(x, data);
      } else if (x.pkg) {
        const data = (await loadPack(x.pack)).files[x.index];
        draw = () => drawFile(x, data);
      }
    } catch (err) {
      draw = () => {
        main.textContent = `Loading failed: ${err.message}. Reload the page to try again.`;
      };
    }
    if (location.hash.slice(1) !== hash) return; // the reader has moved on
    current = hash;
    drawCrumbs(x);
    main.className = x.pkg ? 'code' : '';
    draw();
    shown = x;
  }
  current = hash;
  for (const e of document.querySelectorAll('.target')) e.classList.remove('target');
  const target = line && $('L' + line);
  if (target) target.classList.add('target');
  if (back !== undefined) scrollTo(0, back);
  else if (target) scrollToLine(target);
  else scrollTo(0, 0);
}

function scrollToLine(e) {
  scrollTo(0, e.getBoundingClientRect().top + scrollY - innerHeight / 4);
}

function drawCrumbs(x) {
  const p = x.pkg || x;
  let html = '';
  if (x !== 'home') html = `<a href="#${p.slug}">${esc(p.path)}</a>`;
  if (x.pkg) html += ' / ' + esc(x.name);
  $('crumbs').innerHTML = html;
  $('tools').hidden = !x.marks || !x.pkg;
  $('count').textContent = countMarks(x.marks);
  document.title = x === 'home' ? index.title : `${x.pkg ? x.name : x.path} - ${index.title}`;
}

const countMarks = n => (n ? (n === 1 ? '1 marked' : `${n} marked`) : '');

// A directory of the tree has a name, a path, its package if it has Go files, and the
// directories in it. Its number of marks includes theirs.
function buildTree(pkgs) {
  const root = { name: '', path: '', dirs: [], marks: 0 };
  const byPath = new Map([['', root]]);
  for (const p of pkgs) {
    let d = root;
    for (const name of p.path.split('/')) {
      const path = d.path ? d.path + '/' + name : name;
      let sub = byPath.get(path);
      if (!sub) {
        sub = { name, path, dirs: [], marks: 0 };
        byPath.set(path, sub);
        d.dirs.push(sub);
      }
      d = sub;
    }
    d.pkg = p;
  }
  // finish adds up the marks. It also joins a directory that holds only another directory
  // with that one, as in golang.org/x.
  const finish = d => {
    d.dirs = d.dirs.map(sub => {
      while (!sub.pkg && sub.dirs.length === 1) {
        sub = { ...sub.dirs[0], name: sub.name + '/' + sub.dirs[0].name };
      }
      return finish(sub);
    });
    d.dirs.sort((a, b) => (a.name < b.name ? -1 : 1));
    d.marks = d.dirs.reduce((n, sub) => n + sub.marks, d.pkg ? d.pkg.marks : 0);
    return d;
  };
  return finish(root);
}

// drawTree draws the directories in d, and the files of d, in the element e. What is in a
// directory is drawn when it is opened, because there can be thousands of files.
// Keep says whether to show a file. A directory is open if isOpen says so, and toggled is
// called when the reader opens or closes one.
function drawTree(e, d, keep, isOpen, toggled) {
  const count = x => `<span class="marked">${x.marks || ''}</span>`;
  const hasFiles = d => (d.pkg && d.pkg.files.some(keep)) || d.dirs.some(hasFiles);
  for (const sub of d.dirs) {
    if (!hasFiles(sub)) continue;
    const details = document.createElement('details');
    const name = esc(sub.name);
    const label = sub.pkg ? `<a href="#${sub.pkg.slug}">${name}</a>` : name;
    details.innerHTML = `<summary>${label} ${count(sub)}</summary><div></div>`;
    let drawn = false;
    const fill = () => {
      if (!drawn) drawTree(details.lastChild, sub, keep, isOpen, toggled);
      drawn = true;
    };
    if (isOpen(sub)) {
      details.open = true;
      fill();
    }
    details.firstChild.addEventListener('click', e => {
      if (e.target.closest('a')) return;
      fill();
      toggled(sub, !details.open); // the click is about to change it
    });
    e.append(details);
  }
  for (const f of d.pkg ? d.pkg.files.filter(keep) : []) {
    const div = document.createElement('div');
    div.className = 'file';
    div.innerHTML = `<a href="#${f.slug}">${esc(f.name)}</a> ${count(f)}`;
    e.append(div);
  }
}

// These are remembered while the browser tab is open.
function remember(key, value) {
  try {
    sessionStorage.setItem(key, JSON.stringify(value));
  } catch {}
}
function recall(key, otherwise) {
  try {
    return JSON.parse(sessionStorage.getItem(key)) ?? otherwise;
  } catch {
    return otherwise;
  }
}

function drawHome() {
  main.innerHTML = `<input id="filter" type="search" placeholder="Filter packages and files" aria-label="Filter packages and files">
<div><label><input id="marked" type="checkbox"> Only those with marks</label></div>
<p class="note">Click a triangle to open a directory, or a name to go to its page. The number after a name says how many declarations in it have marks. The marks describe ${esc(index.build)}.</p>
<div id="list" class="tree"></div>`;
  const filter = $('filter');
  const marked = $('marked');
  filter.value = recall('tree-filter', '');
  marked.checked = recall('tree-marked', false);
  const open = new Set(recall('tree-open', []));
  const root = buildTree(index.pkgs);
  const list = () => {
    // Every word must be in the path.
    const words = filter.value.toLowerCase().split(/\s+/).filter(Boolean);
    const match = path => words.every(w => path.toLowerCase().includes(w));
    const keep = f => (f.marks || !marked.checked) && match(f.pkg.path + '/' + f.name);
    // While there is a filter, show what it finds: open each directory above a match.
    // A directory whose own path matches can stay closed.
    let isOpen = d => open.has(d.path);
    let toggled = (d, now) => {
      if (now) open.add(d.path);
      else open.delete(d.path);
      remember('tree-open', [...open]);
    };
    if (words.length) {
      isOpen = d => !match(d.path);
      toggled = () => {};
    }
    $('list').replaceChildren();
    drawTree($('list'), root, keep, isOpen, toggled);
    if (!$('list').firstChild) $('list').innerHTML = '<p class="none">No package or file matches.</p>';
  };
  const changed = () => {
    remember('tree-filter', filter.value);
    remember('tree-marked', marked.checked);
    list();
  };
  filter.addEventListener('input', changed);
  marked.addEventListener('change', changed);
  list();
}

function drawPackage(p, data) {
  const lineRef = d => `#${files[d.file].slug}-L${d.line}`;
  const row = (d, extra = '') =>
    `<li><span class="note">${d.kind}</span> <a href="${lineRef(d)}">${esc(d.name)}</a>${extra}</li>`;
  const list = decls => {
    const methods = Map.groupBy(
      decls.filter(d => d.name.includes('.')),
      d => d.name.split('.')[0]
    );
    const byName = (a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
    const order = { const: 0, var: 1, func: 2, type: 3 };
    const top = decls
      .filter(d => !d.name.includes('.'))
      .sort((a, b) => order[a.kind] - order[b.kind] || byName(a, b));
    const sub = ms => (ms ? `<ul class="methods">${ms.sort(byName).map(m => row(m)).join('')}</ul>` : '');
    let html = '';
    for (const d of top) {
      html += row(d, sub(methods.get(d.name)));
      methods.delete(d.name);
    }
    // These are methods of types that are in the other list.
    for (const ms of methods.values()) html += ms.sort(byName).map(m => row(m)).join('');
    return `<ul class="columns">${html}</ul>`;
  };
  const isExported = d => d.name.split('.').every(s => /^\p{Lu}/u.test(s));
  const exported = data.decls.filter(isExported);
  const others = data.decls.filter(d => !isExported(d));
  let html = `<h2>Files</h2><ul class="columns">`;
  for (const f of p.files) {
    html += `<li><a href="#${f.slug}">${esc(f.name)}</a> <span class="marked">${f.marks || ''}</span>
<span class="note">${esc(f.build || '')}</span></li>`;
  }
  html += '</ul>';
  const subs = index.pkgs.filter(q => q.path.startsWith(p.path + '/'));
  if (subs.length) html += '<h2>Directories</h2><div id="subs" class="tree"></div>';
  if (exported.length) html += `<h2>Exported</h2>${list(exported)}`;
  if (others.length) html += `<details><summary>Not exported (${others.length})</summary>${list(others)}</details>`;
  for (const [name, text] of data.sections) {
    html += `<details><summary>Section of ${esc(name)}</summary><pre>${esc(text)}</pre></details>`;
  }
  main.innerHTML = html;
  if (subs.length) {
    const below = subs.map(q => ({ ...q, path: q.path.slice(p.path.length + 1) }));
    drawTree($('subs'), buildTree(below), () => true, () => false, () => {});
  }
}

const keywords = new Set(
  `break case chan const continue default defer else fallthrough for func go goto if import
  interface map package range return select struct switch type var`.split(/\s+/)
);

// token matches the parts of Go code that look different: comments, strings, and words.
// Numbers are matched so that the letters in them aren't taken for words.
const token =
  /\/\/[^\n]*|\/\*[^]*?\*\/|`[^`]*`|"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|\.?\d[\w.]*|[\p{L}_][\p{L}\p{Nd}_]*/gu;

const digits = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/';

// decodeLinks returns a map from an offset in the text to the fragment to go to.
function decodeLinks(data) {
  const links = new Map();
  let offset = 0;
  let i = 0;
  const next = () => {
    let n = 0;
    for (let shift = 0; ; shift += 5) {
      const d = digits.indexOf(data.links[i++]);
      n += (d & 31) << shift;
      if (d < 32) return n;
    }
  };
  while (i < data.links.length) {
    offset += next();
    const t = 2 * next();
    const line = data.targets[t + 1];
    const x = data.targets[t];
    links.set(offset, line ? `${files[x].slug}-L${line}` : index.pkgs[x].slug);
  }
  return links;
}

function drawFile(f, data) {
  const links = decodeLinks(data);
  const text = data.text;
  let html = '';
  let end = 0;
  const inline = data.inline || [];
  let nextMark = 0;
  // plain adds the text up to an offset, with the inline marks in it or at its end. A mark is
  // never inside a token.
  const plain = to => {
    for (; nextMark < inline.length && inline[nextMark][0] <= to; nextMark++) {
      const [offset, mark] = inline[nextMark];
      html += `${esc(text.slice(end, offset))}<span class="d">${esc(mark)}</span> `;
      end = offset;
    }
    html += esc(text.slice(end, to));
    end = to;
  };
  // span returns a piece of text in a class. A span can't go past the end of a line.
  const span = (cls, s) =>
    s.split('\n').map(l => (l ? `<span class="${cls}">${esc(l)}</span>` : '')).join('\n');
  for (const m of text.matchAll(token)) {
    const s = m[0];
    plain(m.index);
    end = m.index + s.length;
    const link = links.get(m.index);
    const c = s[0];
    let piece;
    if (s.startsWith('//drf:')) piece = span('d', s);
    else if (s.startsWith('//') || s.startsWith('/*')) piece = span('c', s);
    else if (c === '"' || c === '`' || c === "'") piece = span('s', s);
    else if (keywords.has(s)) piece = span('k', s);
    else piece = esc(s);
    html += link ? `<a href="#${link}">${piece}</a>` : piece;
  }
  plain(text.length);

  const marks = Map.groupBy(data.marks, m => m[0]);
  const lines = html.split('\n');
  if (lines.at(-1) === '') lines.pop();
  const out = [];
  lines.forEach((l, i) => {
    const n = i + 1;
    // A declaration with marks begins at the element with class j, for jump.
    let cls = '';
    for (const [, ...ls] of marks.get(n) || []) {
      if (ls.length) out.push(`<div class="m j">${esc(ls.join('\n'))}</div>`);
      else cls = ' class="j"';
    }
    out.push(`<div id="L${n}"${cls}><a class="n" href="#${f.slug}-L${n}" data-n="${n}" aria-label="Line ${n}"></a>${l}</div>`);
  });
  let banner = '';
  if (f.build === 'ignore') {
    banner = `This file isn't part of a package build, so it has no marks.`;
  } else if (f.build) {
    banner = `This file isn't part of the build for ${index.build}, which the marks describe, so it has no marks. The links follow the build for ${f.build}.`;
  }
  if (banner) banner = `<p class="note banner">${esc(banner)}</p>`;
  main.innerHTML = `${banner}<pre id="source">${out.join('')}</pre>`;
}

// jump goes to the next mark, or to the one before if dir is -1.
function jump(dir) {
  const here = innerHeight / 4;
  const marks = [...document.querySelectorAll('#source .j')];
  const top = e => e.getBoundingClientRect().top - here;
  const e = dir > 0 ? marks.find(e => top(e) > 2) : marks.findLast(e => top(e) < -2);
  if (e) scrollToLine(e);
}
$('next').addEventListener('click', () => jump(1));
$('prev').addEventListener('click', () => jump(-1));
addEventListener('keydown', e => {
  if (e.ctrlKey || e.metaKey || e.altKey || e.target.tagName === 'INPUT') return;
  if (e.key === 'n') jump(1);
  if (e.key === 'p') jump(-1);
});
