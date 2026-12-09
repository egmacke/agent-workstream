// Markdown and code highlighting for agent output, without dependencies.
//
// Everything is escaped before any markup is added: no HTML in the text
// ever reaches the page, and links only open http(s) and mailto URLs.
// Covers what Claude writes: headings, paragraphs, emphasis, inline code,
// fenced code (highlighted), lists (nested, ordered, task), quotes,
// tables, rules and links. An unclosed fence (a message still streaming)
// runs to the end of the text.

const ESC = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' };
const esc = (s) => String(s).replace(/[&<>"']/g, (c) => ESC[c]);

// ---------------------------------------------------------------- blocks

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([^`\s]*)[^`]*$/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const RULE = /^ {0,3}([-*_])(?:\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}> ?/;
const ITEM = /^( *)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const TABLE_SEP = /^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)*\|?\s*$/;

export function renderMarkdown(text) {
  return blocks(String(text ?? '').replace(/\r\n?/g, '\n').split('\n'));
}

function startsBlock(l, next) {
  return FENCE.test(l) || HEADING.test(l) || RULE.test(l) || QUOTE.test(l) || ITEM.test(l) ||
    (l.includes('|') && next !== undefined && TABLE_SEP.test(next) && next.includes('-'));
}

function blocks(lines) {
  let out = '';
  for (let i = 0; i < lines.length;) {
    const l = lines[i];
    if (!l.trim()) { i++; continue; }
    let m;
    if ((m = l.match(FENCE))) {
      const fence = m[1], body = [];
      i++;
      while (i < lines.length && !(lines[i].trim().startsWith(fence[0].repeat(fence.length)) && /^ {0,3}[`~]+\s*$/.test(lines[i]))) body.push(lines[i++]);
      i++; // closing fence (or past the end)
      out += codeBlock(body.join('\n'), m[2]);
      continue;
    }
    if ((m = l.match(HEADING))) {
      const n = m[1].length;
      out += `<h${n + 2 > 6 ? 6 : n + 2} class="md-h md-h${n}">${inline(m[2])}</h${n + 2 > 6 ? 6 : n + 2}>`;
      i++;
      continue;
    }
    if (RULE.test(l)) { out += '<hr>'; i++; continue; }
    if (QUOTE.test(l)) {
      const body = [];
      while (i < lines.length && lines[i].trim() && QUOTE.test(lines[i])) body.push(lines[i++].replace(QUOTE, ''));
      out += `<blockquote>${blocks(body)}</blockquote>`;
      continue;
    }
    if (ITEM.test(l)) { i = list(lines, i, (h) => { out += h; }); continue; }
    if (l.includes('|') && i + 1 < lines.length && TABLE_SEP.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      i = table(lines, i, (h) => { out += h; });
      continue;
    }
    const para = [];
    while (i < lines.length && lines[i].trim() && (para.length === 0 || !startsBlock(lines[i], lines[i + 1]))) para.push(lines[i++].trim());
    out += `<p>${para.map(inline).join('<br>')}</p>`;
  }
  return out;
}

function list(lines, i, emit) {
  const first = lines[i].match(ITEM);
  const indent = first[1].length, ordered = /\d/.test(first[2]);
  const start = ordered ? parseInt(first[2], 10) : 1;
  const items = [];
  let loose = false;
  while (i < lines.length) {
    const m = lines[i].match(ITEM);
    if (!m || m[1].length !== indent || /\d/.test(m[2]) !== ordered) break;
    const pad = indent + m[2].length + 1;
    const body = [m[3]];
    i++;
    // Continuation: indented lines, and blank lines followed by indented ones.
    while (i < lines.length) {
      const l = lines[i];
      if (!l.trim()) {
        const nx = lines[i + 1];
        if (nx !== undefined && nx.trim() && nx.length - nx.trimStart().length > indent) { body.push(''); i++; loose = loose || !ITEM.test(nx); continue; }
        break;
      }
      const lead = l.length - l.trimStart().length;
      if (lead > indent) { body.push(l.slice(Math.min(lead, pad))); i++; continue; }
      if (ITEM.test(l) || startsBlock(l, lines[i + 1])) break;
      body.push(l.trim()); // lazy continuation of the item's paragraph
      i++;
    }
    items.push(body);
    if (i < lines.length && !lines[i].trim() && ITEM.test(lines[i + 1] || '') && (lines[i + 1].match(ITEM)[1].length === indent)) { loose = true; i++; }
  }
  const lis = items.map((body) => {
    let h = blocks(body);
    if (!loose) h = h.replace(/^<p>([\s\S]*?)<\/p>/, '$1');
    const task = h.match(/^\[( |x|X)\]\s?/);
    if (task) return `<li class="md-task"><span class="md-box${task[1] === ' ' ? '' : ' on'}" aria-label="${task[1] === ' ' ? 'not done' : 'done'}">${task[1] === ' ' ? '☐' : '☑'}</span> ${h.slice(task[0].length)}</li>`;
    return `<li>${h}</li>`;
  }).join('');
  emit(ordered ? `<ol${start !== 1 ? ` start="${start}"` : ''}>${lis}</ol>` : `<ul>${lis}</ul>`);
  return i;
}

function cells(l) {
  let s = l.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
  return s.split(/(?<!\\)\|/).map((c) => c.trim().replace(/\\\|/g, '|'));
}

function table(lines, i, emit) {
  const head = cells(lines[i]);
  const align = cells(lines[i + 1]).map((c) => (c.startsWith(':') && c.endsWith(':') ? 'center' : c.endsWith(':') ? 'right' : ''));
  i += 2;
  const rows = [];
  while (i < lines.length && lines[i].trim() && lines[i].includes('|')) rows.push(cells(lines[i++]));
  const td = (tag, c, k) => `<${tag}${align[k] ? ` class="md-${align[k]}"` : ''}>${inline(c)}</${tag}>`;
  emit(`<div class="md-table"><table><thead><tr>${head.map((c, k) => td('th', c, k)).join('')}</tr></thead><tbody>${rows.map((r) => `<tr>${head.map((_, k) => td('td', r[k] ?? '', k)).join('')}</tr>`).join('')}</tbody></table></div>`);
  return i;
}

function codeBlock(code, lang) {
  const l = (lang || '').toLowerCase();
  const name = ALIAS[l] || l;
  return `<div class="md-code"><div class="md-code-bar"><span>${esc(lang || 'text')}</span><button class="small md-copy" type="button" data-copy="${esc(code)}">copy</button></div><pre><code>${highlight(code, name)}</code></pre></div>`;
}

// ---------------------------------------------------------------- inline

function safeHref(u) {
  return /^(https?:\/\/|mailto:)/i.test(u) ? u : '';
}

export function inline(s) {
  const keep = [];
  const hold = (h) => `\u0000${keep.push(h) - 1}\u0000`;
  let t = String(s);
  // Code spans first: nothing inside them is markup.
  t = t.replace(/(`+)([^`]|[^`][\s\S]*?[^`])\1(?!`)/g, (_, __, c) => hold(`<code>${esc(c.trim() || c)}</code>`));
  t = esc(t);
  // Links before emphasis, so underscores in URLs stay put.
  t = t.replace(/\[([^\]\u0000]*(?:\u0000\d+\u0000[^\]\u0000]*)*)\]\(\s*([^\s)]+)(?:\s+&quot;[^)]*&quot;)?\s*\)/g, (all, label, href) => {
    const h = safeHref(href);
    return h ? hold(`<a href="${h}" target="_blank" rel="noopener noreferrer">${emph(label)}</a>`) : all;
  });
  t = t.replace(/(^|[\s(])((?:https?:\/\/)[^\s<]*[^\s<.,:;!?'")\]])/g, (_, pre, u) => pre + hold(`<a href="${u}" target="_blank" rel="noopener noreferrer">${u}</a>`));
  t = emph(t);
  return t.replace(/\u0000(\d+)\u0000/g, (_, n) => keep[n]);
}

function emph(t) {
  return t
    .replace(/\*\*(?=\S)([\s\S]*?\S)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[^\w])__(?=\S)([\s\S]*?\S)__(?!\w)/g, '$1<strong>$2</strong>')
    .replace(/(^|[^\w*])\*(?=[^\s*])([^*]*?[^\s*])\*(?!\*)/g, '$1<em>$2</em>')
    .replace(/(^|[^\w])_(?=[^\s_])([^_]*?[^\s_])_(?!\w)/g, '$1<em>$2</em>')
    .replace(/~~(?=\S)([\s\S]*?\S)~~/g, '<del>$1</del>');
}

// ---------------------------------------------------------------- highlighting

const ALIAS = {
  javascript: 'js', jsx: 'js', mjs: 'js', cjs: 'js', node: 'js', typescript: 'ts', tsx: 'ts',
  golang: 'go', py: 'python', python3: 'python', sh: 'bash', shell: 'bash', zsh: 'bash', console: 'bash', shellsession: 'bash',
  yml: 'yaml', jsonc: 'json', json5: 'json', patch: 'diff', xml: 'html', svg: 'html', htm: 'html', vue: 'html',
  rs: 'rust', 'c++': 'cpp', cc: 'cpp', h: 'c', hpp: 'cpp', kt: 'kotlin', rb: 'ruby', dockerfile: 'docker', makefile: 'make', mk: 'make',
  scss: 'css', less: 'css', psql: 'sql', postgres: 'sql', mysql: 'sql', sqlite: 'sql', proto: 'protobuf', tf: 'hcl', terraform: 'hcl',
};

const words = (s) => new Set(s.split(/\s+/).filter(Boolean));
const C_LIKE = { line: ['//'], block: ['/*', '*/'], str: ['"', "'"] };
const JS_KW = 'break case catch class const continue debugger default delete do else export extends finally for from function if import in instanceof let new of return super switch this throw try typeof var void while with yield async await static get set';
const LANGS = {
  js: { ...C_LIKE, str: ['`', '"', "'"], kw: words(JS_KW), lit: words('true false null undefined NaN Infinity'), type: words('Array Object String Number Boolean Promise Map Set Date Error JSON Math console window document') },
  ts: { ...C_LIKE, str: ['`', '"', "'"], kw: words(JS_KW + ' type interface enum implements private public protected readonly declare namespace abstract as keyof satisfies is infer'), lit: words('true false null undefined NaN Infinity'), type: words('string number boolean any unknown never void object bigint symbol Array Record Partial Promise Map Set Date Error') },
  go: { ...C_LIKE, str: ['`', '"', "'"], raw: '`', kw: words('break case chan const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var'), lit: words('true false nil iota'), type: words('string int int8 int16 int32 int64 uint uint8 uint16 uint32 uint64 uintptr byte rune float32 float64 complex64 complex128 bool error any comparable make len cap append new panic recover copy delete close print println min max clear') },
  python: { line: ['#'], str: ['"""', "'''", '"', "'"], kw: words('and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield match case'), lit: words('True False None self cls'), type: words('int str float bool list dict set tuple bytes object type len range print isinstance super open enumerate zip map filter sorted any all min max sum Exception ValueError TypeError KeyError') },
  bash: { line: ['#'], str: ['"', "'"], kw: words('if then else elif fi for while until do done case esac function in return export local readonly declare set unset shift source exit trap select'), lit: words('true false'), type: words('echo printf cd ls cat grep sed awk find xargs git go npm node make curl rm cp mv mkdir chmod sudo test kubectl docker gh stk'), vars: true },
  json: { str: ['"'], lit: words('true false null') },
  yaml: { line: ['#'], str: ['"', "'"], lit: words('true false null yes no on off ~'), keys: true },
  rust: { ...C_LIKE, kw: words('as async await break const continue crate dyn else enum extern fn for if impl in let loop match mod move mut pub ref return self Self static struct super trait type unsafe use where while'), lit: words('true false None Some Ok Err'), type: words('i8 i16 i32 i64 i128 isize u8 u16 u32 u64 u128 usize f32 f64 bool char str String Vec Option Result Box Rc Arc HashMap') },
  java: { ...C_LIKE, kw: words('abstract assert break case catch class const continue default do else enum extends final finally for goto if implements import instanceof interface native new package private protected public return static strictfp super switch synchronized this throw throws transient try void volatile while var record'), lit: words('true false null'), type: words('int long short byte char float double boolean String Object List Map Set Integer') },
  kotlin: { ...C_LIKE, kw: words('as break class continue do else for fun if in interface is null object package return super this throw try typealias val var when while by companion data import private public internal override open sealed suspend'), lit: words('true false null') },
  c: { ...C_LIKE, line: ['//', '#'], kw: words('auto break case const continue default do else enum extern for goto if inline register restrict return sizeof static struct switch typedef union volatile while'), lit: words('NULL true false'), type: words('int char float double long short signed unsigned void bool size_t') },
  cpp: { ...C_LIKE, line: ['//', '#'], kw: words('auto break case catch class const constexpr continue default delete do else enum explicit extern for friend goto if inline namespace new noexcept operator private protected public return sizeof static struct switch template this throw try typedef typename union using virtual volatile while'), lit: words('nullptr NULL true false'), type: words('int char float double long short signed unsigned void bool size_t std string vector map auto') },
  ruby: { line: ['#'], str: ['"', "'"], kw: words('alias and begin break case class def defined do else elsif end ensure for if in module next not or redo rescue retry return self super then undef unless until when while yield require attr_accessor'), lit: words('true false nil') },
  sql: { line: ['--'], block: ['/*', '*/'], str: ["'", '"'], ci: true, kw: words('select from where and or not insert into values update set delete create table index view drop alter add column primary key foreign references join left right inner outer full on group by order having limit offset as distinct union all exists in is null like between case when then else end returning with conflict do nothing begin commit rollback transaction if default unique check'), lit: words('true false null'), type: words('int integer text varchar char boolean bool real float double numeric blob date timestamp bigint serial jsonb json uuid') },
  css: { block: ['/*', '*/'], str: ['"', "'"], css: true },
  html: { html: true },
  docker: { line: ['#'], str: ['"', "'"], ci: true, kw: words('from run cmd label expose env add copy entrypoint volume user workdir arg onbuild stopsignal healthcheck shell as') },
  make: { line: ['#'], str: ['"', "'"], vars: true, keys: true },
  hcl: { line: ['#', '//'], block: ['/*', '*/'], str: ['"'], kw: words('resource data variable output module provider locals terraform for in if'), lit: words('true false null') },
  protobuf: { ...C_LIKE, kw: words('syntax package import option message enum service rpc returns repeated optional required map oneof reserved stream'), type: words('string int32 int64 uint32 uint64 bool bytes double float') },
  toml: { line: ['#'], str: ['"""', "'''", '"', "'"], lit: words('true false'), keys: true },
};
LANGS.ini = LANGS.toml;
LANGS.env = LANGS.bash;

const span = (cls, s) => `<span class="hl-${cls}">${esc(s)}</span>`;

export function highlight(code, lang) {
  if (lang === 'diff') return diff(code);
  const L = LANGS[lang];
  if (!L) return esc(code);
  if (L.html) return markup(code);
  let out = '', i = 0, lineStart = true;
  const n = code.length;
  const at = (s) => code.startsWith(s, i);
  while (i < n) {
    const ch = code[i];
    if (ch === '\n') { out += '\n'; i++; lineStart = true; continue; }
    if (L.block && at(L.block[0])) {
      const e = code.indexOf(L.block[1], i + L.block[0].length);
      const end = e < 0 ? n : e + L.block[1].length;
      out += span('com', code.slice(i, end)); i = end; continue;
    }
    // '#' starts a comment only after whitespace (not in a$#b or #{x});
    // in C and C++ it is a preprocessor line, at the start of a line only.
    const cpre = lang === 'c' || lang === 'cpp';
    const lc = L.line?.find((p) => at(p) && (p !== '#' || (cpre ? lineStart : lineStart || /\s/.test(code[i - 1] || ' '))));
    if (lc) {
      const e = code.indexOf('\n', i), end = e < 0 ? n : e;
      out += span(cpre && lc === '#' ? 'kw' : 'com', code.slice(i, end)); i = end; continue;
    }
    const q = L.str?.find((d) => at(d));
    if (q) {
      let j = i + q.length;
      while (j < n && !code.startsWith(q, j)) {
        if (code[j] === '\\' && q !== L.raw && !(lang === 'bash' && q === "'")) j++;
        else if (code[j] === '\n' && q.length === 1 && q !== '`') break;
        j++;
      }
      const end = Math.min(n, code.startsWith(q, j) ? j + q.length : j);
      const str = code.slice(i, end);
      // YAML/TOML/JSON object keys read better in the key colour.
      const isKey = (lang === 'json' || L.keys) && /^\s*:/.test(code.slice(end, end + 40));
      out += span(isKey ? 'key' : 'str', str); i = end; lineStart = false; continue;
    }
    if (L.vars && ch === '$') {
      const m = code.slice(i).match(/^\$(\{[^}\n]*\}|\(\(?|[A-Za-z_][\w]*|[0-9@#?*!$-])/);
      if (m) { out += span('var', m[0]); i += m[0].length; lineStart = false; continue; }
    }
    if (L.keys && lineStart) {
      const m = code.slice(i).match(/^(\s*)(-\s+)?([\w.\-/[\]]+)(\s*[:=])(?=\s|$)/);
      if (m) { out += esc(m[1] + (m[2] || '')) + span('key', m[3]) + esc(m[4]); i += m[0].length; lineStart = false; continue; }
    }
    if (L.css) {
      const m = code.slice(i).match(/^([\w-]+)(\s*:)(?!:)/);
      if (m && /[{;]\s*$|^\s*$/.test(code.slice(code.lastIndexOf('\n', i - 1) + 1, i))) { out += span('key', m[1]) + esc(m[2]); i += m[0].length; lineStart = false; continue; }
      const sel = code.slice(i).match(/^[.#@][\w-]+/);
      if (sel) { out += span(sel[0][0] === '@' ? 'kw' : 'fn', sel[0]); i += sel[0].length; lineStart = false; continue; }
    }
    if (/[0-9]/.test(ch) && !/[\w$]/.test(code[i - 1] || '')) {
      const m = code.slice(i).match(/^(0[xX][\da-fA-F_]+|0[bB][01_]+|\d[\d_]*(\.\d[\d_]*)?([eE][+-]?\d+)?)[a-zA-Z%]*/);
      out += span('num', m[0]); i += m[0].length; lineStart = false; continue;
    }
    if (/[A-Za-z_$@]/.test(ch)) {
      const m = code.slice(i).match(/^[@A-Za-z_$][\w$]*/);
      const w = m[0], k = L.ci ? w.toLowerCase() : w;
      const after = code.slice(i + w.length).match(/^\s*\(/);
      if (L.kw?.has(k)) out += span('kw', w);
      else if (L.lit?.has(k)) out += span('lit', w);
      else if (L.type?.has(k)) out += span('type', w);
      else if (w[0] === '@') out += span('kw', w);
      else if (after && !L.ci) out += span('fn', w);
      else if (/^[A-Z][a-z]\w*$/.test(w) && lang !== 'bash' && lang !== 'yaml') out += span('type', w);
      else out += esc(w);
      i += w.length; lineStart = false; continue;
    }
    out += esc(ch);
    if (!/\s/.test(ch)) lineStart = false;
    i++;
  }
  return out;
}

function diff(code) {
  return code.split('\n').map((l) => {
    if (/^(\+\+\+|---)\s/.test(l) || /^(diff |index )/.test(l)) return span('meta', l);
    if (l.startsWith('@@')) return span('hunk', l);
    if (l.startsWith('+')) return span('add', l);
    if (l.startsWith('-')) return span('del', l);
    return esc(l);
  }).join('\n');
}

function markup(code) {
  let out = '', i = 0;
  const re = /<!--[\s\S]*?(?:-->|$)|<\/?[A-Za-z][\w:-]*(?:\s+[^\s=>/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*\s*\/?>?/g;
  let m;
  while ((m = re.exec(code))) {
    out += esc(code.slice(i, m.index));
    const t = m[0];
    if (t.startsWith('<!--')) out += span('com', t);
    else {
      const name = t.match(/^<\/?[\w:-]+/)[0];
      let rest = t.slice(name.length);
      const close = rest.match(/\s*\/?>?$/)[0];
      rest = rest.slice(0, rest.length - close.length);
      out += span('kw', name) + rest
        .split(/(\s+[^\s=]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)/).map((p) => {
          const a = p.match(/^(\s+)([^\s=]+)(\s*=\s*)?([\s\S]*)$/);
          return a ? esc(a[1]) + span('key', a[2]) + (a[3] ? esc(a[3]) + span('str', a[4]) : '') : esc(p);
        }).join('') + span('kw', close);
    }
    i = m.index + t.length;
  }
  return out + esc(code.slice(i));
}
