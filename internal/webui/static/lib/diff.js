// Unified diff parser, syntax-neutral inline diff renderer, and safe DOM-only markdown renderer
// for the item detail panel's on-demand "View changes" and "Read the design" drawers.

import { el } from "./components.js";
import { registerMessages, t } from "./i18n.js";
import { messages as detailMessages } from "./messages/detail.js";
registerMessages(detailMessages);
import { reveal } from "./motion.js";

export const LARGE_FILE_LINES = 100;

function cleanDiffPath(raw) {
  let p = String(raw || "").trim();
  if (p.startsWith('"') && p.endsWith('"')) p = p.slice(1, -1);
  if (p === "/dev/null") return "";
  if (p.startsWith("a/") || p.startsWith("b/")) p = p.slice(2);
  if (p.startsWith("./")) p = p.slice(2);
  return p;
}

// parseUnifiedDiff turns a unified git diff into per-file hunks with old/new line numbers.
export function parseUnifiedDiff(text) {
  const src = String(text || "").replace(/\r\n/g, "\n");
  if (!src.trim()) return [];
  const lines = src.split("\n");
  const files = [];
  let cur = null;
  let hunk = null;
  let oldNum = 0;
  let newNum = 0;

  const ensureFile = (path) => {
    if (!cur) {
      cur = { oldPath: "", newPath: "", path: path || "", added: 0, deleted: 0, binary: false, hunks: [] };
      files.push(cur);
    }
    return cur;
  };

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (line.startsWith("diff --git ")) {
      const m = line.match(/^diff --git\s+a\/(.+?)\s+b\/(.+)$/);
      const oldP = m ? cleanDiffPath(m[1]) : "";
      const newP = m ? cleanDiffPath(m[2]) : "";
      cur = { oldPath: oldP, newPath: newP, path: newP || oldP, added: 0, deleted: 0, binary: false, hunks: [] };
      files.push(cur);
      hunk = null;
      continue;
    }
    if (line.startsWith("--- ")) {
      const p = cleanDiffPath(line.slice(4));
      if (!cur || (cur.hunks.length > 0 && p)) {
        cur = { oldPath: p, newPath: "", path: p, added: 0, deleted: 0, binary: false, hunks: [] };
        files.push(cur);
        hunk = null;
      } else if (p) {
        cur.oldPath = p;
        if (!cur.path) cur.path = p;
      }
      continue;
    }
    if (line.startsWith("+++ ")) {
      const p = cleanDiffPath(line.slice(4));
      ensureFile(p);
      if (p) {
        cur.newPath = p;
        cur.path = p;
      }
      continue;
    }
    if (!cur) continue;
    if (line.startsWith("Binary files ") || line === "GIT binary patch") {
      cur.binary = true;
      hunk = null;
      continue;
    }
    const hm = line.match(/^@@\s+-(\d+)(?:,\d+)?\s+\+(\d+)(?:,\d+)?\s+@@(.*)$/);
    if (hm) {
      oldNum = Number(hm[1]);
      newNum = Number(hm[2]);
      hunk = { header: line, oldStart: oldNum, newStart: newNum, lines: [] };
      cur.hunks.push(hunk);
      continue;
    }
    if (!hunk) continue;
    if (line.startsWith("+")) {
      cur.added++;
      hunk.lines.push({ kind: "add", oldNum: null, newNum: newNum++, text: line.slice(1) });
    } else if (line.startsWith("-")) {
      cur.deleted++;
      hunk.lines.push({ kind: "del", oldNum: oldNum++, newNum: null, text: line.slice(1) });
    } else if (line.startsWith(" ")) {
      hunk.lines.push({ kind: "ctx", oldNum: oldNum++, newNum: newNum++, text: line.slice(1) });
    } else if (line.startsWith("\\ ")) {
      hunk.lines.push({ kind: "meta", oldNum: null, newNum: null, text: line });
    }
  }
  return files.filter((f) => f.path || f.hunks.length || f.binary);
}

// hunkOldEnd/hunkNewEnd are the last old/new line number a hunk's context or changed lines cover,
// used to size the "⋯ N unchanged lines" row git-style diffs show between two hunks of one file.
function hunkOldEnd(h) {
  return h.oldStart + h.lines.filter((l) => l.kind === "ctx" || l.kind === "del").length - 1;
}

// isAddedMarkdown reports whether file is a brand-new markdown document (its diff is the whole
// file, so every hunk's old side starts at line 0 — git's own marker for "no such old file"):
// these render as formatted markdown by default, with a toggle back to the raw diff.
function isAddedMarkdown(file) {
  if (file.binary || !file.hunks.length || !/\.md$/i.test(file.path || "")) return false;
  return file.hunks.every((h) => h.oldStart === 0);
}

// addedFileText reconstructs the full text of a file whose diff is entirely additions.
function addedFileText(file) {
  return file.hunks.map((h) => h.lines.filter((l) => l.kind === "add").map((l) => l.text).join("\n")).join("\n");
}

// buildDiffTable renders one file's hunks as a git-style table: old/new line numbers, +/− tinted
// rows, hunk headers, and a collapsed "⋯ N unchanged lines" row for the gap between two hunks.
function buildDiffTable(file) {
  const table = el("div", { class: "ip-diff-table mono" });
  let prevOldEnd = null;
  for (const h of file.hunks) {
    const gap = prevOldEnd != null ? h.oldStart - prevOldEnd - 1 : 0;
    if (prevOldEnd != null && gap > 0) {
      table.append(el("div", { class: "ip-diff-line ip-diff-skip" },
        el("span", { class: "ip-diff-ln" }, ""), el("span", { class: "ip-diff-ln" }, ""), el("span", { class: "ip-diff-sign" }, ""),
        el("span", { class: "ip-diff-code" }, t("detail.change.unchangedLines", { n: gap }))));
    } else {
      table.append(el("div", { class: "ip-diff-line ip-diff-hunk" },
        el("span", { class: "ip-diff-ln" }, ""), el("span", { class: "ip-diff-ln" }, ""), el("span", { class: "ip-diff-sign" }, ""),
        el("span", { class: "ip-diff-code" }, h.header)));
    }
    for (const l of h.lines) {
      const sign = l.kind === "add" ? "+" : l.kind === "del" ? "−" : l.kind === "ctx" ? " " : "";
      table.append(el("div", { class: `ip-diff-line ip-diff-${l.kind}`, dataset: { diffKind: l.kind } },
        el("span", { class: "ip-diff-ln tabular" }, l.oldNum != null ? String(l.oldNum) : ""),
        el("span", { class: "ip-diff-ln tabular" }, l.newNum != null ? String(l.newNum) : ""),
        el("span", { class: "ip-diff-sign", "aria-hidden": "true" }, sign),
        el("span", { class: "ip-diff-code" }, l.text)));
    }
    prevOldEnd = hunkOldEnd(h);
  }
  return table;
}

// renderDiffViewer builds one git-style diff view for every changed file: a compact file list
// with +/− counts up top, then a collapsible per-file unified diff with line numbers. Files
// exceeding largeLimit lines start collapsed; a newly added markdown file renders formatted by
// default with a toggle back to its raw diff (SPEC detail polish, owner decision).
export function renderDiffViewer(files, { largeLimit = LARGE_FILE_LINES } = {}) {
  const wrap = el("div", { class: "ip-diff", dataset: { diffViewer: "" } });
  if (!files.length) {
    wrap.append(el("p", { class: "muted small ip-diff-empty" }, t("detail.change.empty")));
    return wrap;
  }
  wrap.append(el("ul", { class: "ip-diff-filelist" }, files.map((file) =>
    el("li", { class: "ip-diff-filelist-row mono" },
      el("span", { class: "ip-diff-path", title: file.path }, file.path || "(unknown)"),
      el("span", { class: "ip-diff-counts tabular" },
        file.added > 0 ? el("span", { class: "ip-count-add" }, `+${file.added}`) : null,
        file.deleted > 0 ? el("span", { class: "ip-count-del" }, `−${file.deleted}`) : null)))));

  for (const file of files) {
    const lineCount = file.hunks.reduce((sum, h) => sum + h.lines.length, 0);
    const large = lineCount > largeLimit;
    const summary = el("summary", { class: "ip-diff-file-head" },
      el("span", { class: "ip-diff-path mono", title: file.path }, file.path || "(unknown)"),
      el("span", { class: "ip-diff-counts mono tabular" },
        file.added > 0 ? el("span", { class: "ip-count-add" }, `+${file.added}`) : null,
        file.deleted > 0 ? el("span", { class: "ip-count-del" }, `−${file.deleted}`) : null));
    const det = el("details", { class: "ip-diff-file", dataset: { diffFile: file.path, large: large ? "1" : "" } }, summary);
    det.open = !large;
    summary.addEventListener("click", (ev) => {
      ev.preventDefault();
      reveal(det, undefined, { large });
    });

    if (file.binary) {
      det.append(el("p", { class: "muted small ip-diff-binary" }, t("detail.change.binary")));
    } else if (isAddedMarkdown(file)) {
      const docView = el("article", { class: "ip-doc", dataset: { docPath: file.path } }, renderMarkdown(addedFileText(file)));
      const table = buildDiffTable(file);
      table.hidden = true;
      let showingRaw = false;
      const toggle = el("button", {
        type: "button",
        class: "btn btn-ghost btn-sm ip-diff-toggle",
        dataset: { diffToggle: file.path },
        onclick: (ev) => {
          ev.preventDefault();
          showingRaw = !showingRaw;
          reveal(showingRaw ? docView : table, false, { animated: false });
          reveal(showingRaw ? table : docView, true, { large });
          toggle.textContent = t(showingRaw ? "detail.change.formatted" : "detail.change.rawDiff");
        },
      }, t("detail.change.rawDiff"));
      det.append(el("div", { class: "ip-diff-file-body" }, toggle, docView, table));
    } else {
      det.append(buildDiffTable(file));
    }
    wrap.append(det);
  }
  return wrap;
}

// renderCommit shows the text L0 serves for a commit (GET /api/v1/dossiers/{id}/commits/{sha256}).
// Each "commit <object ID>" section holds the message, indented by four spaces, and the diff.
// What L0 did not find it says in a line of its own; here the reader's language says it.
export function renderCommit(text) {
  const sections = String(text || "").split(/^(?=commit [0-9a-f]{40,64}$)/m).filter((s) => s.startsWith("commit "));
  return el("div", { class: "ip-commits" }, sections.map((section) => {
    const at = section.search(/^diff --git /m);
    const [first, ...head] = (at < 0 ? section : section.slice(0, at)).split("\n");
    const message = head.filter((line) => !line || line.startsWith("    ")).map((line) => line.slice(4)).join("\n").trim();
    return el("section", { class: "ip-commit", dataset: { commit: first.slice("commit ".length) } },
      el("p", { class: "ip-commit-oid mono" }, first),
      message
        ? el("pre", { class: "code-block ip-commit-message" }, message)
        : el("p", { class: "muted small", dataset: { commitNote: "message" } }, t("detail.commit.noMessage")),
      at < 0
        ? el("p", { class: "muted small", dataset: { commitNote: "patch" } }, t("detail.commit.noPatch"))
        : renderDiffViewer(parseUnifiedDiff(section.slice(at))));
  }));
}

function safeHref(url) {
  const s = String(url || "").trim();
  if (/^(https?:|mailto:|\/|#)/i.test(s)) return s;
  return "";
}

// renderInline parses inline code, bold, italic, and links into safe DOM nodes (no innerHTML).
function renderInline(text) {
  const nodes = [];
  const re = /`([^`]+)`|\*\*([^*]+)\*\*|\*([^*]+)\*|\[([^\]]+)\]\(([^)]+)\)/g;
  let last = 0;
  let m;
  while ((m = re.exec(text)) !== null) {
    if (m.index > last) nodes.push(document.createTextNode(text.slice(last, m.index)));
    if (m[1] !== undefined) {
      nodes.push(el("code", { class: "ip-doc-code mono" }, m[1]));
    } else if (m[2] !== undefined) {
      nodes.push(el("strong", {}, m[2]));
    } else if (m[3] !== undefined) {
      nodes.push(el("em", {}, m[3]));
    } else if (m[4] !== undefined) {
      const href = safeHref(m[5]);
      nodes.push(href ? el("a", { class: "link", href, target: "_blank", rel: "noopener noreferrer" }, m[4]) : document.createTextNode(m[4]));
    }
    last = re.lastIndex;
  }
  if (last < text.length) nodes.push(document.createTextNode(text.slice(last)));
  return nodes;
}

// tableCells splits one "| a | b |" row; an escaped pipe stays inside its cell.
const tableCells = (line) => line.trim().replace(/\\\|/g, "\0").replace(/^\||\|$/g, "").split("|").map((c) => c.trim().replaceAll("\0", "|"));
const isTable = (lines, i) => lines[i].includes("|") && (lines[i + 1] || "").includes("|") &&
  tableCells(lines[i + 1]).every((c) => /^:?-+:?$/.test(c)) && tableCells(lines[i]).length === tableCells(lines[i + 1]).length;

// tableCell keeps a word such as "a-b/c" whole: a browser breaks after its punctuation, which no wrapping rule but nowrap stops.
function tableCell(tag, text) {
  const cell = el(tag, {}, ...renderInline(text));
  const walk = document.createTreeWalker(cell, NodeFilter.SHOW_TEXT);
  const texts = [];
  while (walk.nextNode()) if (!walk.currentNode.parentElement.closest("code")) texts.push(walk.currentNode); // inline code never wraps
  for (const n of texts) n.replaceWith(...n.data.split(/([!-~]+)/).map((s) => (/[!-~][-/?]/.test(s) ? el("span", { class: "ip-doc-word" }, s) : s)));
  return cell;
}

// renderMarkdown converts markdown text into safe, structured DOM nodes for the item page's readers.
export function renderMarkdown(md) {
  const root = el("div", { class: "ip-doc-body" });
  const lines = String(md || "").replace(/\r\n/g, "\n").split("\n");
  let i = 0;

  while (i < lines.length) {
    const line = lines[i];
    if (!line.trim()) {
      i++;
      continue;
    }
    // Fenced code block
    if (/^\s*```/.test(line)) {
      const codeLines = [];
      i++;
      while (i < lines.length && !/^\s*```/.test(lines[i])) {
        codeLines.push(lines[i]);
        i++;
      }
      if (i < lines.length) i++;
      root.append(el("pre", { class: "ip-doc-pre mono" }, el("code", {}, codeLines.join("\n"))));
      continue;
    }
    // Heading
    const hm = line.match(/^\s{0,3}(#{1,6})\s+(.+?)\s*#*$/);
    if (hm) {
      const level = Math.min(6, hm[1].length);
      root.append(el(`h${level}`, { class: `ip-doc-h ip-doc-h${level}` }, ...renderInline(hm[2])));
      i++;
      continue;
    }
    // Horizontal rule
    if (/^\s*(?:---+|\*\*\*+|___+)\s*$/.test(line)) {
      root.append(el("hr", { class: "ip-doc-hr" }));
      i++;
      continue;
    }
    // Blockquote
    if (/^\s*>\s?/.test(line)) {
      const qLines = [];
      while (i < lines.length && /^\s*>\s?/.test(lines[i])) {
        qLines.push(lines[i].replace(/^\s*>\s?/, ""));
        i++;
      }
      root.append(el("blockquote", { class: "ip-doc-quote" }, ...renderInline(qLines.join(" "))));
      continue;
    }
    // Unordered list
    if (/^\s*[-*+]\s+/.test(line)) {
      const ul = el("ul", { class: "ip-doc-list" });
      while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
        ul.append(el("li", {}, ...renderInline(lines[i].replace(/^\s*[-*+]\s+/, ""))));
        i++;
      }
      root.append(ul);
      continue;
    }
    // Ordered list
    if (/^\s*\d+\.\s+/.test(line)) {
      const ol = el("ol", { class: "ip-doc-list" });
      while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
        ol.append(el("li", {}, ...renderInline(lines[i].replace(/^\s*\d+\.\s+/, ""))));
        i++;
      }
      root.append(ol);
      continue;
    }
    // Table
    if (isTable(lines, i)) {
      const cols = tableCells(line);
      const body = [];
      for (i += 2; i < lines.length && lines[i].trim() && lines[i].includes("|"); i++) body.push(tableCells(lines[i]));
      root.append(el("div", { class: "table-wrap" }, el("table", { class: "table" },
        el("thead", {}, el("tr", {}, cols.map((c) => tableCell("th", c)))),
        el("tbody", {}, body.map((cells) => el("tr", {}, cols.map((_, n) => tableCell("td", cells[n] || ""))))))));
      continue;
    }
    // Paragraph. It always takes the current line: one no block above accepted (an indented "# x") must not stall the loop.
    const pLines = [];
    while (i < lines.length && lines[i].trim() && !(pLines.length && (isTable(lines, i) || /^\s*(?:```|#{1,6}\s|>\s?|[-*+]\s|\d+\.\s|(?:---+|\*\*\*+|___+)\s*$)/.test(lines[i])))) {
      pLines.push(lines[i].trim());
      i++;
    }
    root.append(el("p", { class: "ip-doc-p" }, ...renderInline(pLines.join(" "))));
  }
  return root;
}
