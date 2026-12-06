package web

import (
	"html"
	"html/template"
	"strings"
)

// The dashboard's shared look and frame. Every page starts with {{head "Title"}}. An admin page
// follows it with {{shell "key"}} — the sidebar with that page marked — and ends with
// {{foot .JobID}} (the job dock, the confirm dialog and the shared script) before closing the
// frame with shellEnd. The family-facing pages (home, help, login, the wizard) use a plain
// centred column instead.

const cssText = `
:root{--bg:#0d0f14;--panel:#11141a;--card:#171b23;--card2:#1d222c;--line:#252b37;--line2:#343c4c;--fg:#e8eaf0;--muted:#98a2b3;--dim:#6b7588;--accent:#5b8cff;--ok:#3ecf8e;--warn:#f0b429;--bad:#f2555a;--r:12px;color-scheme:dark}
*{box-sizing:border-box}html{-webkit-text-size-adjust:100%;font-size:clamp(15px,10.5px + .32vw,18.5px)}
body{margin:0;background:var(--bg);color:var(--fg);font:1rem/1.55 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
a{color:var(--accent)}h1{font-size:1.6rem;line-height:1.25;margin:0 0 4px;letter-spacing:-.01em}h2{font-size:1.067rem;margin:0}h3{font-size:1rem;margin:22px 0 10px}
code{background:#0a0c10;border:1px solid var(--line);padding:1px 6px;border-radius:6px;font:.9em ui-monospace,Menlo,Consolas,monospace;word-break:break-word}
.muted{color:var(--muted)}.sub{color:var(--muted);margin:0 0 24px}.foot{color:var(--muted);font-size:0.867rem;margin-top:24px}
.hint{color:var(--muted);font-size:0.867rem;margin:5px 0 0}

.wrap{max-width:1560px;margin:0 auto;padding:clamp(20px,2.2vw,40px) clamp(16px,3vw,56px) 40px}.wrap.narrow{max-width:30rem;padding-top:9vh}.wrap.mid{max-width:56rem}
.topbar{background:var(--panel);border-bottom:1px solid var(--line)}
.topbar>div{max-width:1560px;margin:0 auto;padding:8px clamp(8px,2.4vw,48px);scrollbar-width:none;display:flex;align-items:center;gap:4px;overflow-x:auto}
.topbar .brand{padding:4px 14px 4px 6px}.topbar .grow{flex:1}.topbar .nav{white-space:nowrap}
@media(max-width:560px){.topbar .brand span:last-child{display:none}}
.tiles{display:grid;grid-template-columns:repeat(auto-fill,minmax(min(18rem,100%),1fr));gap:12px;margin:0 0 8px}
.tile{display:grid;grid-template-columns:auto minmax(0,1fr);gap:14px;align-items:center;background:var(--card);border:1px solid var(--line);border-radius:var(--r);padding:16px 18px;text-decoration:none;color:inherit;transition:border-color .12s,transform .12s}
.tile:hover{border-color:var(--accent);transform:translateY(-1px)}
.tile .emoji{display:grid;place-items:center;width:46px;height:46px;border-radius:12px;background:var(--card2);font-size:1.6rem;color:var(--accent)}
.tile h3{margin:0;font-size:1.067rem}.tile p{margin:2px 0 0;color:var(--muted);font-size:0.9rem}
.stepper{display:flex;flex-wrap:wrap;gap:8px;margin:0 0 22px;padding:0;list-style:none;font-size:0.9rem;color:var(--muted)}
.stepper li{display:flex;align-items:center;gap:8px;padding:5px 12px 5px 6px;border:1px solid var(--line);border-radius:99px}
.stepper li i{font-style:normal;display:grid;place-items:center;width:22px;height:22px;border-radius:50%;background:var(--card2);font-weight:700;font-size:0.8rem}
.stepper li.on{color:var(--fg);border-color:var(--accent);background:rgba(91,140,255,.09)}.stepper li.on i{background:var(--accent);color:#fff}
.stepper li.done i{background:rgba(62,207,142,.18);color:var(--ok)}
.pick{display:flex;align-items:flex-start;gap:10px;padding:9px 12px;border:1px solid var(--line);border-radius:10px;margin:0 0 6px;cursor:pointer;font-weight:400}
.pick:hover{border-color:var(--line2)}.pick input{margin-top:4px}.pick small{display:block;color:var(--muted);font-size:0.867rem}
.shell{display:grid;grid-template-columns:clamp(212px,15vw,290px) minmax(0,1fr);min-height:100vh}
.side{background:var(--panel);border-right:1px solid var(--line);padding:16px 12px;position:sticky;top:0;height:100vh;display:flex;flex-direction:column;gap:2px;overflow:auto}
.brand{display:flex;align-items:center;gap:10px;padding:6px 10px 18px;font-weight:650;font-size:1.033rem;color:var(--fg);text-decoration:none}
.brand .logo{display:grid;place-items:center;width:30px;height:30px;border-radius:8px;background:rgba(91,140,255,.16);color:var(--accent)}
.nav{display:flex;align-items:center;gap:10px;padding:8px 10px;border-radius:8px;color:var(--muted);text-decoration:none;font-size:0.967rem;font-weight:500}
.nav:hover{background:var(--card);color:var(--fg)}.nav.on{background:rgba(91,140,255,.14);color:#fff}.nav.on svg{color:var(--accent)}
.side .sep{margin:16px 10px 4px;font-size:0.733rem;letter-spacing:.08em;text-transform:uppercase;color:var(--dim)}.side .grow{flex:1}
.ico{flex:none}
.main{min-width:0}
.page{max-width:1760px;margin:0 auto;padding:clamp(20px,2.2vw,40px) clamp(16px,3vw,56px) 0;min-height:100vh;display:flex;flex-direction:column}
.page.wide{max-width:none}.page>*{flex:none}
.head{display:flex;justify-content:space-between;align-items:flex-start;gap:16px;flex-wrap:wrap;margin-bottom:22px}
.head .sub{margin:0;max-width:70ch}
.row{display:flex;flex-wrap:wrap;gap:8px;align-items:center}.row.end{justify-content:flex-end}
@media(max-width:860px){.shell{display:block}.side{position:static;height:auto;flex-direction:row;align-items:center;padding:8px;border-right:0;border-bottom:1px solid var(--line)}
.side{scrollbar-width:none;gap:2px}.side .sep,.side .grow,.side .brand span:last-child{display:none}.side .brand{padding:4px 8px}.nav{white-space:nowrap}}
@media(max-width:640px){.head{flex-direction:column;align-items:stretch}.head .row .btn{flex:1}.list>.item{grid-template-columns:minmax(0,1fr)}.list>.item.lead{grid-template-columns:auto minmax(0,1fr)}.list>.item.lead>:last-child{grid-column:1/-1}.list>.item .btn{width:100%}.panel{padding:16px}.ph{align-items:flex-start}table.stack tr:first-child{display:none}table.stack tr{display:block;padding:10px 0;border-bottom:1px solid var(--line)}table.stack tr:last-child{border-bottom:0}table.stack td{display:flex;justify-content:space-between;align-items:center;gap:14px;border:0;padding:4px 0;text-align:right}table.stack td:before{content:attr(data-label);color:var(--muted);font-size:.87rem;text-align:left;flex:none}table.stack td:empty{display:none}table.stack td form{justify-content:flex-end}td,th{padding:9px 6px}.dock .out{max-height:45vh}.btn{white-space:normal}}

.panel{background:var(--card);border:1px solid var(--line);border-radius:var(--r);padding:18px 20px;margin:0 0 16px}
.panel.danger{border-color:rgba(242,85,90,.35)}.panel.warn{border-color:rgba(240,180,41,.4);background:rgba(240,180,41,.05)}
.panel>h2{margin:0 0 12px}.panel p{margin:8px 0}.panel>:last-child{margin-bottom:0}
.ph{display:flex;justify-content:space-between;align-items:center;gap:12px;flex-wrap:wrap;margin-bottom:12px}.ph p{margin:2px 0 0}
details.panel>summary{cursor:pointer;font-weight:600;font-size:1.067rem;list-style:none;display:flex;align-items:center;gap:8px}
details.panel>summary::-webkit-details-marker{display:none}
details.panel>summary:before{content:"›";display:inline-block;color:var(--muted);transition:transform .15s}details.panel[open]>summary:before{transform:rotate(90deg)}
details.panel[open]>summary{margin-bottom:16px}
details.more{margin:8px 0}details.more>summary{cursor:pointer;color:var(--accent);font-size:0.9rem}details.more>div,details.more>p{color:var(--muted);font-size:0.9rem}

.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(16rem,1fr));gap:14px}
.card{background:var(--card);border:1px solid var(--line);border-radius:var(--r);padding:18px;text-decoration:none;color:inherit;display:block}
a.card:hover{border-color:var(--accent)}.card h3{margin:0 0 6px;font-size:1.133rem}.card p{margin:0;color:var(--muted);font-size:0.933rem}

.tag{display:inline-flex;align-items:center;gap:6px;font-size:0.8rem;font-weight:600;padding:2px 9px;border-radius:99px;background:rgba(152,162,179,.14);color:var(--muted);vertical-align:middle;white-space:nowrap}
.tag:before{content:"";width:6px;height:6px;border-radius:50%;background:currentColor}
.tag.ok{background:rgba(62,207,142,.13);color:var(--ok)}.tag.bad{background:rgba(242,85,90,.14);color:var(--bad)}.tag.warn{background:rgba(240,180,41,.14);color:var(--warn)}
.badge{display:inline-block;font-size:0.733rem;font-weight:600;padding:1px 7px;border-radius:99px;margin-left:8px;vertical-align:middle}
.badge.caution{background:rgba(240,180,41,.14);color:var(--warn)}.badge.destructive{background:rgba(242,85,90,.15);color:var(--bad)}
.badge.root{background:rgba(152,162,179,.14);color:var(--muted)}.badge.slow{background:rgba(91,140,255,.15);color:var(--accent)}

table{width:100%;border-collapse:collapse;margin:0}td,th{text-align:left;padding:10px 8px;border-bottom:1px solid var(--line);vertical-align:middle}
th{font-size:0.8rem;font-weight:600;letter-spacing:.04em;text-transform:uppercase;color:var(--dim)}tr:last-child td{border-bottom:0}
.scroll{overflow-x:auto;-webkit-overflow-scrolling:touch}

.btn{display:inline-flex;align-items:center;justify-content:center;gap:6px;background:var(--accent);color:#fff;border:1px solid transparent;border-radius:8px;padding:8px 14px;font-family:inherit;font-weight:600;font-size:0.933rem;line-height:1.3;cursor:pointer;text-decoration:none;white-space:nowrap}
.btn:hover{filter:brightness(1.1)}.btn.gray{background:var(--card2);border-color:var(--line2);color:var(--fg)}.btn.gray:hover{border-color:var(--dim)}
.btn.green{background:#1f9d5c}.btn.red{background:#d0353b}.btn.sm{padding:5px 11px;font-size:0.867rem}
.btn:disabled{opacity:.45;cursor:not-allowed;filter:none}
.btn:focus-visible,a:focus-visible,.in:focus-visible,summary:focus-visible{outline:2px solid var(--accent);outline-offset:2px}
.lnk{background:none;border:0;color:var(--accent);cursor:pointer;font:inherit;font-size:0.867rem;padding:2px 4px}

.banner,.flash,.note{padding:11px 14px;border-radius:10px;margin:0 0 16px;border:1px solid;font-size:0.967rem}
.banner{background:rgba(242,85,90,.1);border-color:rgba(242,85,90,.5);color:#ffb9b6}
.flash{background:rgba(91,140,255,.1);border-color:rgba(91,140,255,.5)}.flash.err{background:rgba(242,85,90,.1);border-color:rgba(242,85,90,.5);color:#ffb9b6}
.note{background:rgba(240,180,41,.08);border-color:rgba(240,180,41,.4);color:#f6d58a}

.in{width:100%;padding:8px 11px;background:#0a0c10;color:var(--fg);border:1px solid var(--line2);border-radius:8px;font:inherit;font-size:0.967rem}
.in:focus{border-color:var(--accent);outline:0}select.in{appearance:auto}
.field{margin:0 0 16px}.field>label,.lbl{display:block;font-weight:600;font-size:0.9rem;margin:0 0 5px}
.cols{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(16rem,100%),1fr));gap:0 18px}
fieldset{border:1px solid var(--line2);border-radius:10px;padding:10px 14px;margin:0 0 16px}legend{padding:0 6px;font-weight:600;font-size:0.9rem}

.kv{display:grid;grid-template-columns:max-content 1fr;gap:9px 20px;margin:0;font-size:0.967rem}.kv .k{color:var(--muted)}
@media(max-width:560px){.kv{grid-template-columns:1fr;gap:2px 0}.kv .k{margin-top:8px}}
.stats{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(14rem,100%),1fr));gap:12px;margin:0 0 16px}
.stat{background:var(--card);border:1px solid var(--line);border-radius:var(--r);padding:14px 16px}
.stat .k{color:var(--muted);font-size:0.867rem}.stat .v{font-size:1.333rem;font-weight:650;margin-top:2px}.stat .d{color:var(--muted);font-size:0.867rem;margin-top:5px}
.meter{background:#0a0c10;border-radius:99px;height:6px;overflow:hidden;margin-top:8px}
.meter>i{display:block;height:100%;border-radius:99px;background:var(--ok)}.meter>i.warn{background:var(--warn)}.meter>i.hot{background:var(--bad)}
.good{color:var(--ok)}.poor{color:var(--bad)}
.live{display:inline-flex;align-items:center;gap:7px;font-size:.82rem;color:var(--muted);white-space:nowrap}
.live:before{content:"";width:7px;height:7px;border-radius:50%;background:var(--ok);animation:pulse 2s ease-in-out infinite}
.live.stale{color:var(--warn)}.live.stale:before{background:var(--warn);animation:none}
@keyframes pulse{50%{opacity:.35}}

.list{padding:0}.list>.item{display:grid;grid-template-columns:minmax(0,1fr) auto;gap:16px;align-items:center;padding:13px 18px;border-bottom:1px solid var(--line)}
.list>.item:last-child{border-bottom:0}.item.lead{grid-template-columns:auto minmax(0,1fr) auto}.item h4{margin:0;font-size:1rem}.item p{margin:2px 0 0;color:var(--muted);font-size:0.9rem}
.item .emoji{font-size:1.6rem}.item.off{opacity:.65}
pre.box,.out{background:#0a0c10;border:1px solid var(--line);border-radius:8px;padding:12px;overflow:auto;white-space:pre-wrap;word-break:break-word;font:0.867rem/1.5 ui-monospace,Menlo,Consolas,monospace;margin:0}
pre.box{max-height:320px}.out{min-height:60px;max-height:55vh}

.dockwrap{position:sticky;bottom:0;margin-top:auto;padding:16px 0;pointer-events:none;z-index:5}
.dock{pointer-events:auto;background:var(--card2);border:1px solid var(--line2);border-radius:var(--r);box-shadow:0 -8px 30px rgba(0,0,0,.45);overflow:hidden}
.dock>header{display:flex;align-items:center;gap:10px;padding:10px 14px;font-size:0.933rem;font-weight:600}.dock>header #jobstatus{flex:1;min-width:0}
.dock .out{border:0;border-top:1px solid var(--line);border-radius:0;max-height:38vh}
.dock .dot{flex:none;width:16px;height:16px;border-radius:50%;display:grid;place-items:center;font-size:0.733rem;line-height:1;color:#0d0f14}
.dock[data-state=run] .dot{border:2.5px solid var(--line2);border-top-color:var(--accent);animation:sp 1s linear infinite}
.dock[data-state=ok] .dot{background:var(--ok)}.dock[data-state=ok] .dot:before{content:"✓"}
.dock[data-state=fail] .dot{background:var(--bad)}.dock[data-state=fail] .dot:before{content:"!"}
.dock[data-state=fail]{border-color:rgba(242,85,90,.6)}
.spin{display:inline-block;width:15px;height:15px;border:3px solid var(--line2);border-top-color:var(--accent);border-radius:50%;animation:sp 1s linear infinite;vertical-align:-2px;margin-right:9px}
@keyframes sp{to{transform:rotate(360deg)}}

dialog.modal{background:var(--card2);color:var(--fg);border:1px solid var(--line2);border-radius:14px;padding:22px 24px;width:min(460px,calc(100vw - 32px));box-shadow:0 20px 60px rgba(0,0,0,.6)}
dialog.modal::backdrop{background:rgba(5,7,10,.65)}dialog.modal h2{font-size:1.2rem;margin:0 0 8px}dialog.modal p{margin:0 0 4px;color:var(--muted);white-space:pre-line}
dialog.modal .row{margin-top:20px}

.md{font-size:1.033rem;line-height:1.65}
.md h1{font-size:1.6rem;margin:6px 0 14px;border-bottom:1px solid var(--line);padding-bottom:8px}
.md h2{font-size:1.267rem;margin:28px 0 8px}.md h3{font-size:1.067rem;margin:20px 0 6px}
.md p{margin:10px 0}.md img{max-width:100%}
.md ul,.md ol{padding-left:22px;margin:8px 0}.md li{margin:5px 0}
.md table{width:100%;border-collapse:collapse;margin:14px 0;font-size:0.967rem}
.md th,.md td{border:1px solid var(--line2);padding:7px 11px;text-align:left}.md th{background:var(--card);text-transform:none;letter-spacing:0;font-size:inherit;color:inherit}
.md pre{background:#0a0c10;border:1px solid var(--line);border-radius:8px;padding:12px;overflow:auto}
.md pre code{background:none;border:0;padding:0}
.md blockquote{border-left:3px solid var(--accent);margin:14px 0;padding:6px 14px;color:var(--muted);background:rgba(91,140,255,.06)}
.md hr{border:0;border-top:1px solid var(--line);margin:24px 0}
`

// icons are the sidebar's line icons, as the inside of a 24×24 SVG.
var icons = map[string]string{
	"server":   `<rect x="3" y="4" width="18" height="7" rx="2"/><rect x="3" y="13" width="18" height="7" rx="2"/><path d="M7 7.5h.01M7 16.5h.01"/>`,
	"overview": `<rect x="3" y="3" width="7" height="9" rx="1.5"/><rect x="14" y="3" width="7" height="5" rx="1.5"/><rect x="14" y="12" width="7" height="9" rx="1.5"/><rect x="3" y="16" width="7" height="5" rx="1.5"/>`,
	"apps":     `<rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="3" width="7" height="7" rx="1.5"/><rect x="3" y="14" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/>`,
	"updates":  `<circle cx="12" cy="12" r="9"/><path d="M12 16V8M8.5 11.5 12 8l3.5 3.5"/>`,
	"backup":   `<ellipse cx="12" cy="6" rx="8" ry="3"/><path d="M4 6v6c0 1.7 3.6 3 8 3s8-1.3 8-3V6M4 12v6c0 1.7 3.6 3 8 3s8-1.3 8-3v-6"/>`,
	"drives":   `<path d="M3 13h18M5.5 5h13L21 13v5a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1v-5z"/><path d="M7 16h.01M11 16h.01"/>`,
	"remote":   `<circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3c2.5 2.6 3.8 5.6 3.8 9s-1.3 6.4-3.8 9c-2.5-2.6-3.8-5.6-3.8-9S9.5 5.6 12 3z"/>`,
	"commands": `<path d="M4 6h10M18 6h2M4 12h4M12 12h8M4 18h12"/><circle cx="16" cy="6" r="2"/><circle cx="10" cy="12" r="2"/><circle cx="18" cy="18" r="2"/>`,
	"terminal": `<rect x="3" y="4" width="18" height="16" rx="2"/><path d="m7 9 3 3-3 3M13 15h4"/>`,
	"home":     `<path d="M4 11 12 4l8 7v8a1 1 0 0 1-1 1h-4v-6H9v6H5a1 1 0 0 1-1-1z"/>`,
	"guide":    `<path d="M5 4h11a3 3 0 0 1 3 3v13H8a3 3 0 0 1-3-3z"/><path d="M5 17a3 3 0 0 1 3-3h11"/>`,
	"cert":     `<path d="M12 3 5 6v5c0 4.5 2.9 8.3 7 10 4.1-1.7 7-5.5 7-10V6z"/><path d="m9 12 2 2 4-4"/>`,
	"lock":     `<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/>`,
	"logout":   `<path d="M9 4H5a1 1 0 0 0-1 1v14a1 1 0 0 0 1 1h4M15 16l4-4-4-4M19 12H9"/>`,
}

func icon(name string) string {
	return `<svg class="ico" viewBox="0 0 24 24" width="1.2em" height="1.2em" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">` + icons[name] + `</svg>`
}

// navItems is the sidebar, in order. A "" key is a section label.
var navItems = []struct{ key, href, label string }{
	{"overview", "/admin", "Overview"},
	{"apps", "/admin/apps", "Apps"},
	{"updates", "/admin/updates", "Updates"},
	{"backup", "/admin/backup", "Backups"},
	{"drives", "/admin/devices", "Drives"},
	{"remote", "/admin/remote", "Remote access"},
	{"", "", "Tools"},
	{"commands", "/admin/commands", "Command Center"},
	{"terminal", "/admin/terminal", "Terminal"},
}

// pageHead opens the document: everything up to and including the shared stylesheet. The page
// may add its own <style> or <link> after it.
func pageHead(title string) template.HTML {
	return template.HTML(`<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>` + html.EscapeString(title) + `</title>
<style>` + cssText + `</style>`)
}

// pageShell closes the head and opens the admin frame with the sidebar, the page named by
// active marked as the current one. "wide" lets the page use the full width (the terminal).
func pageShell(active string, opts ...string) template.HTML {
	var b strings.Builder
	b.WriteString(`</head><body><div class="shell"><aside class="side">
<a class="brand" href="/admin"><span class="logo">` + icon("server") + `</span><span>Home server</span></a>
<nav aria-label="Admin" style="display:contents">`)
	for _, n := range navItems {
		if n.key == "" {
			b.WriteString(`<div class="sep">` + n.label + `</div>`)
			continue
		}
		cur := ""
		if n.key == active {
			cur = ` on" aria-current="page`
		}
		b.WriteString(`<a class="nav` + cur + `" href="` + n.href + `">` + icon(n.key) + n.label + `</a>`)
	}
	b.WriteString(`</nav><div class="grow"></div>
<a class="nav" href="/">` + icon("home") + `Home portal</a>
<a class="nav" href="/logout">` + icon("logout") + `Log out</a>
</aside><main class="main"><div class="page`)
	for _, o := range opts {
		if o == "wide" {
			b.WriteString(" wide")
		}
	}
	b.WriteString(`">`)
	return template.HTML(b.String())
}

// pageTop closes the head and opens a family-facing page: the same brand and link style as the
// admin sidebar, as a bar across the top, then a centred column. active marks the current link;
// "bare" leaves the links out (the wizard, before there is anything to link to), and "narrow" /
// "mid" pick a tighter column.
func pageTop(active string, opts ...string) template.HTML {
	bare, width := false, ""
	for _, o := range opts {
		switch o {
		case "bare":
			bare = true
		case "narrow", "mid":
			width = " " + o
		}
	}
	var b strings.Builder
	b.WriteString(`</head><body><header class="topbar"><div>
<a class="brand" href="/"><span class="logo">` + icon("server") + `</span><span>Home server</span></a>`)
	if !bare {
		for _, n := range []struct{ key, href, label string }{
			{"home", "/", "Apps"}, {"guide", "/help", "Setup guide"}, {"cert", "/root.crt", "Certificate"}} {
			cur := ""
			if n.key == active {
				cur = ` on" aria-current="page`
			}
			b.WriteString(`<a class="nav` + cur + `" href="` + n.href + `">` + icon(n.key) + n.label + `</a>`)
		}
		b.WriteString(`<span class="grow"></span><a class="nav" href="/admin">` + icon("lock") + `Admin</a>`)
	}
	b.WriteString(`</div></header><main class="wrap` + width + `">`)
	return template.HTML(b.String())
}

// topEnd closes what pageTop opened.
const topEnd = `</main></body></html>`

// shellEnd closes what pageShell opened.
const shellEnd = `</div></main></div></body></html>`

// pageFoot ends an admin page's content: the dock a job's progress and output appear in (pinned
// to the bottom of the window while there is something to show), the dialog that asks before a
// risky action, and the shared script. jobID is the job already running, to pick up again; the
// "reload" option refreshes the page once that job succeeds.
func pageFoot(jobID string, opts ...string) template.HTML {
	reload := ""
	for _, o := range opts {
		if o == "reload" {
			reload = ` data-reload="1"`
		}
	}
	return template.HTML(`<div class="dockwrap"><section id="dock" class="dock" data-state="" aria-label="Running operation" hidden>
<header><span class="dot" aria-hidden="true"></span><span id="jobstatus" role="status" aria-live="polite"></span>
<button type="button" class="lnk" id="docktoggle" aria-expanded="true">Hide output</button>
<button type="button" class="lnk" id="dockclose" hidden>Close</button></header>
<div id="out" class="out" role="log" aria-live="polite" data-job="` + html.EscapeString(jobID) + `"` + reload + `></div>
</section></div>
<dialog id="ask" class="modal"><form method="dialog"><h2 id="asktitle"></h2><p id="askmsg"></p>
<div class="row end"><button class="btn gray" value="no">Cancel</button><button class="btn" id="askok" value="yes">Continue</button></div></form></dialog>
<script>` + adminJS + `</script>`)
}

// adminJS is the shared client of the admin pages.
//
// Jobs (jobs.go): a button with data-slug starts that Command Center command (POST /admin/run);
// one with data-post/data-body POSTs there instead; a form marked data-job posts its fields.
// Either way the server answers with a job ID and the dock follows the job by polling
// /admin/job — through a reload (#out's data-job), a dropped connection or Caddy restarting,
// because the job runs on the server regardless. data-reload refreshes the server-rendered page
// once the job succeeds; the dock then shows the finished job on the fresh page — folded, or
// with its output open for data-reload="open" (a setup whose output holds a login to save).
//
// Asking first: data-confirm on a button or form opens the dialog with that text (its first
// question as the heading) and the action's own label on the confirming button. For /admin/run
// the server-side confirmation token is sent along.
const adminJS = `
var out=document.getElementById('out'), dock=document.getElementById('dock'), jobStatus=document.getElementById('jobstatus'),
    dockToggle=document.getElementById('docktoggle'), dockClose=document.getElementById('dockclose'), askDlg=document.getElementById('ask');
function jobButtons(){ return document.querySelectorAll('button[data-slug],button[data-post]'); }
function allJobButtons(){ return document.querySelectorAll('button[data-slug],button[data-post],form[data-job] button'); }
function setBusy(b){ allJobButtons().forEach(function(x){ x.disabled=b||x.dataset.off==='1'; }); }
function sleep(ms){ return new Promise(function(r){ setTimeout(r,ms); }); }
function say(t){ jobStatus.textContent=t; }
function dockState(state,text){ dock.hidden=false; dock.dataset.state=state; if(text!=null) say(text); dockClose.hidden=(state==='run'); }
function showOut(open){ out.hidden=!open; dockToggle.textContent=open?'Hide output':'Show output'; dockToggle.setAttribute('aria-expanded',open?'true':'false'); if(open) out.scrollTop=out.scrollHeight; }
dockToggle.addEventListener('click',function(){ showOut(out.hidden); });
dockClose.addEventListener('click',function(){ dock.hidden=true; });
function ask(msg, okLabel, danger){
  if(!msg) return Promise.resolve(true);
  if(!askDlg.showModal) return Promise.resolve(window.confirm(msg));
  var m=msg.match(/\?\s+/), rest=m?msg.slice(m.index+m[0].length):'';
  document.getElementById('asktitle').textContent=m?msg.slice(0,m.index+1):msg;
  var body=document.getElementById('askmsg'); body.textContent=rest; body.hidden=!rest;
  var ok=document.getElementById('askok'); ok.textContent=okLabel||'Continue'; ok.className='btn'+(danger?' red':'');
  return new Promise(function(resolve){
    askDlg.returnValue='';
    askDlg.addEventListener('close',function(){ resolve(askDlg.returnValue==='yes'); },{once:true});
    askDlg.showModal();
  });
}
function label(el){ return el ? (el.dataset.ok||el.textContent.trim()) : ''; }
function isDanger(el){ return !!el && (el.classList.contains('red')||el.dataset.danger==='1'); }
async function startJob(url, body, reload){
  setBusy(true); out.textContent=''; dockState('run','Starting…'); showOut(true);
  try{
    var res=await fetch(url,{method:'POST',headers:{'Content-Type':'application/x-www-form-urlencoded'},body:body});
    var txt=await res.text();
    if(!res.ok){ out.textContent=txt; dockState('fail','Not started'); setBusy(false); return; }
    follow(JSON.parse(txt).id, reload);
  }catch(e){ out.textContent='request failed: '+e; dockState('fail','Not started'); setBusy(false); }
}
async function runCmd(btn){
  var confirmMsg=btn.dataset.confirm;
  if(!(await ask(confirmMsg, label(btn), isDanger(btn)))) return;
  var url=btn.dataset.post||'/admin/run', body=btn.dataset.body||('slug='+encodeURIComponent(btn.dataset.slug));
  if(btn.dataset.slug && confirmMsg) body+='&confirm='+encodeURIComponent(btn.dataset.slug); // server-side guard for destructive ops
  startJob(url, body, btn.dataset.reload);
}
// follow shows a job until it ends. quiet is for a job that already finished before this page
// loaded: its result is shown folded, and nothing is said if the server no longer knows it.
async function follow(id, reload, quiet, open){
  var from=0;
  out.textContent='';
  if(!quiet){ setBusy(true); dockState('run','Working…'); showOut(true); }
  for(;;){
    var wait=1000;
    try{
      var r=await fetch('/admin/job?id='+encodeURIComponent(id)+'&from='+from,{cache:'no-store'});
      if(r.redirected || r.status===401){ if(!quiet){ dockState('fail','You were signed out (did the dashboard restart?). The command keeps running on the server — sign in again to check on it.'); setBusy(false); } return; }
      if(r.status===404){ if(!quiet){ dockState('fail','The dashboard restarted, so this job\'s output is gone. The command itself kept running on the server.'); setBusy(false); } return; }
      var j=await r.json();
      if(j.out){ out.textContent+=j.out; out.scrollTop=out.scrollHeight; }
      from=j.next;
      if(!j.done){ if(quiet){ quiet=false; setBusy(true); showOut(true); } dockState('run', j.title+' · '+j.elapsed); }
      else{
        dockState(j.ok?'ok':'fail', (j.ok?'Finished: ':'Failed: ')+j.title+' · '+j.elapsed);
        setBusy(false);
        if(quiet) showOut(!j.ok||!!open);
        if(j.ok && reload){ // refresh the server-rendered page; the dock comes back there, folded
          try{ sessionStorage.setItem('hsdone', id); sessionStorage.setItem('hsopen', reload==='open'?'1':''); }catch(e){}
          setTimeout(function(){ location.href=location.pathname; }, 900);
        }
        return;
      }
    }catch(e){
      if(quiet) return;
      dockState('run','Waiting for the server… (the command keeps running even while this page can\'t reach it)');
      wait=3000;
    }
    await sleep(wait);
  }
}
jobButtons().forEach(function(b){ b.addEventListener('click',function(){ runCmd(b); }); });
// A form marked data-job posts its fields and follows the job the server starts for it.
document.querySelectorAll('form[data-job]').forEach(function(f){ f.addEventListener('submit',async function(e){
  e.preventDefault();
  if(!(await ask(f.dataset.confirm, label(e.submitter), isDanger(e.submitter)))) return;
  startJob(f.action, new URLSearchParams(new FormData(f)).toString(), f.dataset.reload);
}); });
// Any other form with data-confirm is asked about, then submitted the ordinary way.
document.querySelectorAll('form[data-confirm]:not([data-job])').forEach(function(f){ f.addEventListener('submit',async function(e){
  e.preventDefault();
  if(await ask(f.dataset.confirm, label(e.submitter), isDanger(e.submitter))) f.submit();
}); });
document.querySelectorAll('button[data-copy]').forEach(function(b){ b.addEventListener('click',function(){
  var was=b.textContent;
  navigator.clipboard.writeText(b.dataset.copy).then(function(){ b.textContent='Copied'; setTimeout(function(){ b.textContent=was; },1500); });
}); });
// A [data-live] region is re-rendered by the server every data-every seconds (15 by default)
// while the tab is visible, so what it shows is the state now, not at page load. The element
// named by data-stamp says when it was last checked, or that the dashboard stopped answering.
document.querySelectorAll('[data-live]').forEach(function(el){
  var stamp=document.getElementById(el.dataset.stamp), busy=false;
  async function tick(){
    if(document.hidden || busy) return;
    busy=true;
    try{
      var r=await fetch(el.dataset.live,{cache:'no-store'});
      if(!r.ok || r.redirected) throw 0;
      el.innerHTML=await r.text();
      if(stamp){ stamp.className='live'; stamp.textContent='Live · checked '+new Date().toLocaleTimeString(); }
    }catch(e){ if(stamp){ stamp.className='live stale'; stamp.textContent='Not refreshing — the dashboard didn\'t answer'; } }
    busy=false;
  }
  setInterval(tick, (+el.dataset.every||15)*1000);
  document.addEventListener('visibilitychange', function(){ if(!document.hidden) tick(); });
});
(function(){
  var done=null, open=false;
  try{ done=sessionStorage.getItem('hsdone'); open=sessionStorage.getItem('hsopen')==='1'; sessionStorage.removeItem('hsdone'); sessionStorage.removeItem('hsopen'); }catch(e){}
  if(out.dataset.job) follow(out.dataset.job, out.dataset.reload);
  else if(done){ showOut(false); follow(done, false, true, open); }
})();`
