package subs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"rsc.io/qr"
)

const FormatHTML Format = "html"

const pageStyle = `
@font-face{font-family:Inter;src:url(/assets/inter-cyrillic.woff2) format("woff2");font-weight:100 900;font-display:swap;unicode-range:U+0400-052F}
@font-face{font-family:Inter;src:url(/assets/inter-latin.woff2) format("woff2");font-weight:100 900;font-display:swap;unicode-range:U+0000-00FF,U+2000-206F}
:root{color-scheme:dark;--bg:#12121d;--fg:#f4f3fa;--muted:#b9b5c9;--border:rgba(255,255,255,.1);--glass:rgba(44,42,60,.52);--rim:rgba(255,255,255,.22);--edge:rgba(255,255,255,.09);--primary:#b9a5fc;--primary-fg:#201936;--soft:#272735;--soft-fg:#edeaf7;--ok:#a5f4ce;--ok-bg:rgba(33,70,59,.55);--warn:#ffd9a0;--warn-bg:rgba(74,55,30,.55);--bad:#ffb4ab;--bad-bg:rgba(74,34,34,.55)}
*{box-sizing:border-box}
html,body{margin:0}
body{min-height:100vh;background:var(--bg);color:var(--fg);font:15px/1.48 Inter,-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,system-ui,sans-serif;isolation:isolate;padding-bottom:38px}
a{color:var(--primary)}
header,main{width:min(1000px,calc(100% - 40px));margin:auto}
header{display:flex;align-items:center;gap:10px;padding:32px 0 22px;border-bottom:1px solid var(--border);font-size:22px;font-weight:680;letter-spacing:-.06em}
header svg{width:32px;height:32px;flex:none}
h1,h2,p{margin:0}
h1{font-size:clamp(31px,5vw,46px);font-weight:600;letter-spacing:-.067em;line-height:1.12}
h2{font-size:21px;font-weight:585;letter-spacing:-.045em}
.muted{color:var(--muted)}
.heading{display:flex;align-items:center;justify-content:space-between;gap:12px;margin:32px 0 22px}
.pill{flex:none;padding:5px 11px;border-radius:30px;font-size:13px;border:1px solid rgba(255,255,255,.12)}
.pill:before{content:"●";font-size:10px;margin-right:7px}
.pill.ok{color:var(--ok);background:var(--ok-bg);border-color:rgba(161,242,205,.19)}
.pill.warn{color:var(--warn);background:var(--warn-bg);border-color:rgba(255,217,160,.18)}
.pill.bad{color:var(--bad);background:var(--bad-bg);border-color:rgba(255,180,171,.18)}
.hint{color:var(--muted);font-size:14px;margin:-8px 0 20px}
.grid{display:grid;grid-template-columns:minmax(0,1.48fr) minmax(270px,1fr);gap:16px;align-items:stretch}
.card{background:var(--glass);background-image:linear-gradient(180deg,rgba(255,255,255,.08),transparent 46%);-webkit-backdrop-filter:blur(22px) saturate(185%);backdrop-filter:blur(22px) saturate(185%);border-radius:25px;padding:27px;min-width:0;box-shadow:inset 0 1px 0 0 var(--rim),inset 0 0 0 1px var(--edge),0 14px 44px -16px rgba(6,8,20,.55),0 2px 8px -3px rgba(0,0,0,.3)}
.traffic{grid-column:1}
.connect{grid-column:2;grid-row:1/3;display:flex;flex-direction:column;align-items:center;justify-content:center;text-align:center;gap:0}
.connect:only-child{grid-column:1/-1}
.history{grid-column:1}
.amount{display:flex;align-items:baseline;gap:8px;margin:11px 0 16px}
.amount b{font-size:clamp(49px,7vw,69px);line-height:1.04;letter-spacing:-.07em;font-weight:565}
.amount span{font-size:23px;color:#d4cde4}
.meter{display:block;width:100%;height:7px;border-radius:9px;background:rgba(255,255,255,.09);overflow:hidden}
.labels{display:flex;justify-content:space-between;gap:10px;font-size:13px;margin:8px 0 19px}
.expiry{display:flex;justify-content:space-between;align-items:flex-end;gap:12px;padding-top:14px;border-top:1px solid var(--border)}
.expiry .right{display:flex;flex-direction:column;align-items:flex-end;text-align:right}
.expiry strong{font-weight:600}
.expiry time{font-size:13px}
.qrbox{display:grid;place-items:center;width:min(100%,214px);margin:18px 0;padding:8px;border:0;border-radius:18px;background:#fff;overflow:hidden;cursor:zoom-in}
.qrbox img{width:100%;height:auto;aspect-ratio:1;display:block;border-radius:10px;image-rendering:pixelated}
.connect p{max-width:30ch;margin-top:5px;font-size:14px}
.soft,.primary{padding:10px 12px;border:1px solid rgba(255,255,255,.15);border-radius:12px;text-align:center;font:inherit}
.soft{background:var(--soft);color:var(--soft-fg);cursor:pointer}
.primary{background:var(--primary);color:var(--primary-fg);font-weight:650;text-decoration:none}
.copy{width:min(100%,260px)}
#feedback{display:block;min-height:1px;margin-top:8px;font-size:13px;color:var(--muted);overflow-wrap:anywhere}
.apps{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));width:min(100%,260px);gap:8px;margin-top:12px;font-size:13px}
.apps a,.apps button{padding:7px 8px;border:1px solid rgba(255,255,255,.15);border-radius:10px;background:rgba(255,255,255,.05);color:var(--soft-fg);text-decoration:none;font:inherit;text-align:center;cursor:pointer}
.apps a:hover,.apps button:hover{background:rgba(255,255,255,.12)}
.stores{max-width:100%;margin-top:12px;font-size:13px;color:var(--muted)}
.stores summary{cursor:pointer}
.stores p{margin-top:8px;line-height:1.9}
.manual{width:min(100%,260px);margin-top:12px;font-size:13px;color:var(--muted)}
.manual summary{cursor:pointer}
.manual input{width:100%;margin-top:8px;padding:10px;border:1px solid var(--border);border-radius:10px;background:rgba(0,0,0,.25);color:var(--fg);font:12px ui-monospace,Menlo,monospace}
.line{display:flex;align-items:center;justify-content:space-between;gap:12px}
.seg{display:flex;padding:3px;border-radius:10px;background:rgba(10,9,25,.4)}
.seg button{padding:5px 9px;border:0;border-radius:8px;background:none;color:#c6c1d7;font:inherit;font-size:12px;cursor:pointer}
.seg button[aria-pressed=true]{background:rgba(255,255,255,.16);color:#fff}
.plot{position:relative;display:flex;align-items:stretch;gap:3px;height:90px;margin-top:18px;border-bottom:1px solid var(--border);background:repeating-linear-gradient(to top,transparent 0 29px,rgba(255,255,255,.05) 29px 30px)}
.tip{position:absolute;z-index:1;pointer-events:none;white-space:nowrap;transform:translateY(calc(-100% - 6px));padding:5px 9px;border:1px solid var(--rim);border-radius:9px;background:#28263e;box-shadow:0 4px 14px #0005;font-size:12px;font-weight:550}
.bar{flex:1;min-width:0;display:flex;align-items:flex-end;justify-content:center;padding:0 1px;border:0;background:none;cursor:pointer}
.bar svg{display:block;width:100%;max-width:32px;border-radius:4px 4px 0 0;background:linear-gradient(#b6a1ff,#7664cc);opacity:.69}
.bar[aria-pressed=true] svg,.bar:hover svg{background:linear-gradient(#c7f6ff,#7cb7de);opacity:1}
.bar.old{display:none}
.ends{display:flex;justify-content:space-between;gap:10px;margin:5px 0 10px;font-size:12px;color:var(--muted)}
.detail{display:flex;justify-content:space-between;gap:10px;font-size:14px;color:#ece8ff}
.detail b{font-weight:550}
.detail span{color:#cad5e6}
.support{margin-top:24px;text-align:center;font-size:14px}
dialog{display:none;width:min(385px,90vw);padding:20px;border:1px solid var(--border);border-radius:22px;background:#242231;color:#fff}
dialog[open]{display:block}
dialog img{width:100%;display:block;margin-top:14px;border-radius:14px;image-rendering:pixelated}
dialog::backdrop{background:rgba(6,6,18,.79)}
dialog button{width:32px;height:32px;border:0;border-radius:50%;background:rgba(255,255,255,.1);color:#fff;font-size:21px;line-height:1;cursor:pointer}
.backdrop{position:fixed;inset:0;z-index:-1;overflow:hidden;pointer-events:none;background:radial-gradient(120% 90% at 50% 0%,#1d1a33,transparent 70%),var(--bg)}
.backdrop span{position:absolute;border-radius:9999px}
.backdrop .violet{width:62rem;height:52rem;top:-22rem;right:-18rem;background:radial-gradient(closest-side,rgba(124,77,255,.38),rgba(104,64,220,.14) 55%,transparent)}
.backdrop .teal{width:56rem;height:46rem;bottom:-20rem;left:-16rem;background:radial-gradient(closest-side,rgba(64,190,205,.3),rgba(52,170,190,.1) 58%,transparent)}
.backdrop .indigo{width:44rem;height:38rem;top:28%;left:18%;background:radial-gradient(closest-side,rgba(72,60,160,.28),transparent)}
.backdrop .rose{width:30rem;height:26rem;bottom:4%;right:6%;background:radial-gradient(closest-side,rgba(180,70,150,.17),transparent)}
button:focus-visible,a:focus-visible,summary:focus-visible{outline:3px solid #c3b5fc;outline-offset:2px}
@media(prefers-reduced-transparency:reduce){.card{background:#1f1d2b;-webkit-backdrop-filter:none;backdrop-filter:none}}
@supports not ((backdrop-filter:blur(1px)) or (-webkit-backdrop-filter:blur(1px))){.card{background:#1f1d2b}}
@media(max-width:700px){
header,main{width:calc(100% - 28px)}
header{padding:17px 0 14px}
.heading{margin:21px 0 16px}
.grid{display:flex;flex-direction:column;gap:12px}
.card{padding:20px;border-radius:21px}
.connect{display:grid;grid-template-columns:minmax(0,1fr) 130px;gap:0 10px;align-items:center;text-align:left}
.connect h2{align-self:end}
.connect p{align-self:start;margin-top:4px}
.qrbox{grid-column:2;grid-row:1/3;width:100%;margin:0;padding:6px}
.copy,.manual,#feedback,.apps,.stores{grid-column:1/-1}
.copy{width:100%;margin-top:14px}
.apps,.manual{width:100%}
.plot{gap:2px}
.bar{padding:0}
}
`

const pageScript = `
(function(){
var page=document.getElementById("page");
var link=page?page.getAttribute("data-link")||"":"";
var copy=document.querySelector(".copy");
var feedback=document.getElementById("feedback");
function copyLink(app){
function done(ok){
copy.textContent=ok?"Скопировано ✓":"Скопировать ссылку";
feedback.textContent=ok?"Ссылка скопирована":"Скопируй ссылку вручную: "+link;
if(app)feedback.textContent+=". В "+app+" выбери «Подписки» → «Добавить подписку» и вставь ссылку.";
}
function fallback(){var t=document.createElement("textarea");t.value=link;t.style.position="fixed";t.style.opacity="0";document.body.appendChild(t);t.select();var ok=false;try{ok=document.execCommand("copy")}catch(e){}t.remove();done(ok)}
if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(link).then(function(){done(true)},fallback)}else{fallback()}
}
if(copy)copy.addEventListener("click",function(){copyLink()});
document.querySelectorAll(".apps button").forEach(function(b){b.addEventListener("click",function(){copyLink(b.textContent)})});
var dialog=document.querySelector("dialog");
var qr=document.querySelector(".qrbox");
if(dialog&&qr&&typeof dialog.showModal==="function"){qr.addEventListener("click",function(){dialog.showModal()});dialog.querySelector(".close").addEventListener("click",function(){dialog.close()})}
var plot=document.querySelector(".plot");
if(!plot)return;
var bars=Array.prototype.slice.call(plot.querySelectorAll(".bar"));
var tip=plot.querySelector(".tip");
function hideTip(){tip.hidden=true}
function showTip(bar){
tip.textContent=bar.getAttribute("aria-label");
tip.hidden=false;
var x=bar.offsetLeft+(bar.offsetWidth-tip.offsetWidth)/2;
tip.style.left=Math.max(0,Math.min(x,plot.clientWidth-tip.offsetWidth))+"px";
tip.style.top=(bar.offsetHeight-bar.firstElementChild.getBoundingClientRect().height)+"px";
}
var segs=Array.prototype.slice.call(document.querySelectorAll(".seg button"));
var ends=document.querySelectorAll(".ends span");
var detail=document.querySelector(".detail");
var range=7;
function visible(){return bars.slice(Math.max(0,bars.length-range))}
function scale(){
var vis=visible(),max=0;
vis.forEach(function(b){max=Math.max(max,+b.dataset.bytes||0)});
bars.forEach(function(b){var v=+b.dataset.bytes||0;b.firstElementChild.setAttribute("height",(max>0?Math.max(v/max*100,v>0?2:0):0)+"%")});
}
function select(bar){
bars.forEach(function(b){b.setAttribute("aria-pressed",String(b===bar))});
if(!detail)return;
detail.textContent="";
var name=document.createElement("b");name.textContent=bar.dataset.label;
var sum=document.createElement("span");sum.textContent=bar.dataset.text;
detail.appendChild(name);detail.appendChild(sum);
}
function render(n){
hideTip();
range=n;scale();
segs.forEach(function(b){b.setAttribute("aria-pressed",String(+b.dataset.days===n))});
bars.forEach(function(b,i){var old=i<bars.length-n;b.classList.toggle("old",old);b.tabIndex=old?-1:0});
var vis=visible();
if(vis.length){if(ends.length>1){ends[0].textContent=vis[0].dataset.label;ends[1].textContent=vis[vis.length-1].dataset.label}select(vis[vis.length-1])}
}
segs.forEach(function(b){b.addEventListener("click",function(){render(+b.dataset.days)})});
bars.forEach(function(b){
b.addEventListener("mouseenter",function(){showTip(b)});
b.addEventListener("mouseleave",hideTip);
b.addEventListener("focus",function(){showTip(b)});
b.addEventListener("blur",hideTip);
b.addEventListener("click",function(){select(b)});
});
document.addEventListener("keydown",function(e){if(e.key==="Escape")hideTip()});
window.addEventListener("resize",hideTip);
render(7);
})();
`

const brandSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32" aria-hidden="true"><defs><linearGradient id="brand-g" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#8b5cf6"/><stop offset="1" stop-color="#06b6d4"/></linearGradient></defs><rect width="32" height="32" rx="9" fill="url(#brand-g)"/><g fill="none" stroke="#fff" stroke-width="2.3" stroke-linecap="round" stroke-linejoin="round"><path d="M7 12.5h11.5a3.2 3.2 0 1 0-3.2-3.2"/><path d="M7 17h15.5a3.4 3.4 0 1 1-3.4 3.4" opacity=".92"/><path d="M7 21.5h6" opacity=".75"/></g></svg>`

const pageHTML = `<!doctype html>
<html lang="ru">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<meta name="robots" content="noindex, nofollow">
<meta name="theme-color" content="#12121d">
<link rel="icon" href="{{.Icon}}">
<title>{{.DocumentTitle}}</title>
<style>{{.Style}}</style>
</head>
<body>
<div class="backdrop" aria-hidden="true"><span class="violet"></span><span class="teal"></span><span class="indigo"></span><span class="rose"></span></div>
<header>` + brandSVG + `{{.Title}}</header>
<main id="page" data-link="{{.Link}}">
<div class="heading"><h1>Моя подписка</h1><span class="pill {{.StatusKind}}">{{.Status}}</span></div>
{{- if .Hint}}
<p class="hint">{{.Hint}}</p>
{{- end}}
<div class="grid">
{{- if .TrafficTitle}}
<section class="card traffic">
<h2>{{.TrafficTitle}}</h2>
<div class="amount"><b>{{.TrafficValue}}</b><span>{{.TrafficUnit}}</span></div>
{{- if .Limited}}
<svg class="meter" aria-hidden="true"><rect width="{{.Percent}}%" height="100%" rx="3.5" fill="url(#usage)"/><defs><linearGradient id="usage"><stop stop-color="#9271ec"/><stop offset="1" stop-color="#ccacff"/></linearGradient></defs></svg>
{{- end}}
<div class="labels muted"><span>Использовано {{.UsedText}}</span><span>{{.LimitText}}</span></div>
{{- if .PaidDate}}
<div class="expiry"><span class="muted">Оплачено до</span><span class="right"><strong>{{.PaidDate}}</strong><time class="muted" datetime="{{.PaidStamp}}">{{.PaidTime}}</time></span></div>
{{- end}}
</section>
{{- end}}
{{- if .Link}}
<section class="card connect">
<h2>Подключить устройство</h2>
<p class="muted">Отсканируй QR-код или скопируй ссылку для ручного импорта.</p>
{{- if .QR}}
<button class="qrbox" type="button" aria-label="Увеличить QR-код"><img src="{{.QR}}" alt="QR-код подписки"></button>
{{- end}}
<button class="soft copy" type="button">Скопировать ссылку</button>
<small id="feedback" role="status"></small>
{{- if .Apps}}
<div class="apps">{{range .Apps}}{{if .Deep}}<a href="{{.Deep}}">{{.Name}}</a>{{else}}<button type="button" title="Скопировать ссылку для {{.Name}}">{{.Name}}</button>{{end}}{{end}}</div>
<details class="stores"><summary>Нет приложения?</summary><p>{{range $i, $a := .Apps}}{{if $i}}<br>{{end}}<b>{{$a.Name}}:</b> {{range $j, $s := $a.Stores}}{{if $j}} · {{end}}<a href="{{$s.URL}}">{{$s.Name}}</a>{{end}}{{end}}</p></details>
{{- end}}
<details class="manual"><summary>Показать ссылку</summary><input id="link" readonly value="{{.Link}}" aria-label="Ссылка подписки" spellcheck="false"></details>
</section>
{{- end}}
{{- if .Bars}}
<section class="card history">
<div class="line"><h2>Трафик по дням</h2><div class="seg" aria-label="Период"><button type="button" data-days="7" aria-pressed="true">7 дн.</button><button type="button" data-days="30" aria-pressed="false">30 дн.</button></div></div>
<div class="plot" role="group" aria-label="Выбрать день">
{{- range .Bars}}
<button class="bar{{if .Old}} old{{end}}" type="button" data-label="{{.Label}}" data-bytes="{{.Bytes}}" data-text="{{.Text}} за день" aria-label="{{.Label}} · {{.Text}}" aria-pressed="{{if .Selected}}true{{else}}false{{end}}"{{if .Old}} tabindex="-1"{{end}}><svg height="{{.Percent}}%" aria-hidden="true"></svg></button>
{{- end}}
<span class="tip" role="tooltip" hidden></span>
</div>
<div class="ends"><span>{{.FirstDay}}</span><span>{{.LastDay}}</span></div>
<div class="detail"><b>{{.LastDay}}</b><span>{{.LastText}}</span></div>
</section>
{{- end}}
</div>
{{- if .Support}}
<p class="support"><a href="{{.Support}}">Поддержка</a></p>
{{- end}}
</main>
{{- if .QR}}
<dialog><div class="line"><h2>QR-код подписки</h2><button class="close" type="button" aria-label="Закрыть">×</button></div><img src="{{.QR}}" alt="Увеличенный QR-код подписки"></dialog>
{{- end}}
<script>{{.Script}}</script>
</body>
</html>
`

var (
	pageTemplate = template.Must(template.New("page").Parse(pageHTML))
	pageCSP      = fmt.Sprintf("default-src 'none'; style-src %s; script-src %s; img-src data:; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
		cspHash(pageStyle), cspHash(pageScript))
	pageIcon    = template.URL("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(brandSVG)))
	hostPattern = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(:[0-9]{1,5})?$`)
	ruMonths    = [...]string{"января", "февраля", "марта", "апреля", "мая", "июня", "июля", "августа", "сентября", "октября", "ноября", "декабря"}
	ruShort     = [...]string{"янв.", "фев.", "мар.", "апр.", "мая", "июн.", "июл.", "авг.", "сен.", "окт.", "ноя.", "дек."}
)

type store struct {
	Name string
	URL  string
}

type app struct {
	Name   string
	Scheme string
	Stores []store
}

var pageApps = []app{
	{Name: "Happ", Scheme: "happ://add/", Stores: []store{
		{"App Store (RU)", "https://apps.apple.com/ru/app/happ-proxy-utility-plus/id6746188973"},
		{"App Store", "https://apps.apple.com/us/app/happ-proxy-utility/id6504287215"},
		{"Google Play", "https://play.google.com/store/apps/details?id=com.happproxy"},
	}},
	{Name: "v2RayTun", Scheme: "v2raytun://import/", Stores: []store{
		{"App Store", "https://apps.apple.com/app/id6476628951"},
		{"Google Play", "https://play.google.com/store/apps/details?id=com.v2raytun.android"},
	}},
	{Name: "SimpleXray", Stores: []store{
		{"Android (APK)", "https://github.com/IvanTopGaming/SimpleXray/releases"},
	}},
	{Name: "ITG Ray", Stores: []store{
		{"Windows и Linux", "https://github.com/IvanTopGaming/ITG_Ray/releases"},
	}},
}

type pageApp struct {
	Name   string
	Deep   template.URL
	Stores []store
}

type pageBar struct {
	Label    string
	Text     string
	Bytes    int64
	Percent  int64
	Old      bool
	Selected bool
}

type pageData struct {
	Title         string
	DocumentTitle string
	Icon          template.URL
	Style         template.CSS
	Script        template.JS
	Status        string
	StatusKind    string
	Hint          string
	TrafficTitle  string
	TrafficValue  string
	TrafficUnit   string
	Limited       bool
	Percent       int64
	UsedText      string
	LimitText     string
	PaidDate      string
	PaidTime      string
	PaidStamp     string
	Link          string
	QR            template.URL
	Apps          []pageApp
	Support       string
	Bars          []pageBar
	FirstDay      string
	LastDay       string
	LastText      string
}

func cspHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

func wantsPage(r *http.Request) bool {
	return r.URL.Query().Get("format") == "" &&
		r.Header.Get("X-Hwid") == "" &&
		strings.HasPrefix(r.UserAgent(), "Mozilla/") &&
		strings.Contains(r.Header.Get("Accept"), "text/html")
}

func subscriptionLink(r *http.Request, token string) string {
	if !hostPattern.MatchString(r.Host) {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	switch r.Header.Get("X-Forwarded-Proto") {
	case "https":
		scheme = "https"
	case "http":
		scheme = "http"
	}
	return scheme + "://" + r.Host + "/" + token
}

func (s *Server) servePage(ctx context.Context, w http.ResponseWriter, r *http.Request, token string) outcome {
	res := outcome{format: FormatHTML}
	ctx, cancel := context.WithTimeout(ctx, coreTimeout)
	defer cancel()
	view, err := s.core.Subscription(ctx, Request{SubToken: token, UserAgent: r.UserAgent(), Daily: true})
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
		res.code, res.status = http.StatusNotFound, "not_found"
		return res
	case err != nil:
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		res.code, res.status, res.err = http.StatusServiceUnavailable, "core_unavailable", err
		return res
	}
	res.status = view.Status
	data := s.pageData(view, subscriptionLink(r, token))
	var buf bytes.Buffer
	if err := pageTemplate.Execute(&buf, data); err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		res.code, res.status, res.err = http.StatusInternalServerError, "render_failed", err
		return res
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", pageCSP)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	res.code = http.StatusOK
	return res
}

func (s *Server) pageData(view *View, link string) pageData {
	d := pageData{
		Title:         brandTitle(view),
		DocumentTitle: brandTitle(view) + " — подписка",
		Icon:          pageIcon,
		Style:         template.CSS(pageStyle),
		Script:        template.JS(pageScript),
		Support:       supportURL(view),
		Link:          link,
	}
	switch view.Status {
	case StatusOK:
		d.StatusKind, d.Status = "ok", "Активна"
	case StatusHWIDRequired:
		d.StatusKind, d.Status = "ok", "Активна"
		d.Hint = "Тариф проверяет устройство. Разреши приложению передавать идентификатор устройства (HWID)."
	case StatusExpired:
		d.StatusKind, d.Status = "bad", "Подписка истекла"
		d.Hint = "Продли подписку, чтобы вернуть доступ."
	case StatusTrafficExceeded:
		d.StatusKind, d.Status = "warn", "Трафик исчерпан"
		d.Hint = "Лимит трафика на период закончился."
	case StatusDeviceLimit:
		d.StatusKind, d.Status = "warn", "Лимит устройств"
		d.Hint = "На тарифе достигнут лимит устройств."
	case StatusTrialUsed:
		d.StatusKind, d.Status = "warn", "Пробный период использован"
		d.Hint = "Это устройство уже использовало пробный период."
	default:
		d.StatusKind, d.Status = "bad", "Доступ закрыт"
		d.Hint = "Напиши в поддержку, если это ошибка."
	}
	if link != "" {
		d.QR = qrDataURL(link)
		for _, a := range pageApps {
			entry := pageApp{Name: a.Name, Stores: a.Stores}
			if a.Scheme != "" {
				entry.Deep = template.URL(a.Scheme + link)
			}
			d.Apps = append(d.Apps, entry)
		}
	}
	if view.Status == StatusExpired {
		return d
	}
	if view.TrafficLimitBytes != nil {
		limit := *view.TrafficLimitBytes
		remaining := max(limit-view.TrafficUsedBytes, 0)
		if view.RemainingBytes != nil {
			remaining = min(limit, max(*view.RemainingBytes, 0))
		}
		used := limit - remaining
		d.Limited = true
		d.TrafficTitle = "Остаток трафика"
		d.TrafficValue, d.TrafficUnit = trafficParts(remaining)
		d.UsedText = formatBytes(used)
		d.LimitText = "из " + formatBytes(limit)
		if limit > 0 {
			d.Percent = int64(float64(used) * 100 / float64(limit))
		}
	} else {
		d.TrafficTitle = "Трафик"
		d.TrafficValue, d.TrafficUnit = trafficParts(view.TrafficUsedBytes)
		d.UsedText = formatBytes(view.TrafficUsedBytes)
		d.LimitText = "без лимита"
	}
	if view.ExpiresAt != nil {
		expires := view.ExpiresAt.In(s.loc)
		zone, _ := expires.Zone()
		d.PaidDate = fmt.Sprintf("%d %s %d", expires.Day(), ruMonths[expires.Month()-1], expires.Year())
		d.PaidTime = expires.Format("15:04") + " " + zone
		d.PaidStamp = expires.Format(time.RFC3339)
	}
	d.Bars, d.FirstDay, d.LastDay, d.LastText = pageBars(view.Daily)
	return d
}

func pageBars(days []DayTraffic) ([]pageBar, string, string, string) {
	if len(days) == 0 {
		return nil, "", "", ""
	}
	bars := make([]pageBar, 0, len(days))
	var maxBytes int64
	for _, day := range days {
		bytes := sumBytes(day.Up, day.Down)
		bars = append(bars, pageBar{Label: dayLabel(day.Day), Bytes: bytes, Text: formatBytes(bytes)})
		maxBytes = max(maxBytes, bytes)
	}
	for i := range bars {
		if maxBytes > 0 {
			bars[i].Percent = int64(float64(bars[i].Bytes)/float64(maxBytes)*100 + 0.5)
		}
		bars[i].Old = i < len(bars)-7
	}
	last := bars[len(bars)-1]
	bars[len(bars)-1].Selected = true
	firstVisible := max(len(bars)-7, 0)
	return bars, bars[firstVisible].Label, last.Label, last.Text + " за день"
}

func dayLabel(day string) string {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return day
	}
	return fmt.Sprintf("%d %s", t.Day(), ruShort[t.Month()-1])
}

func sumBytes(up, down int64) int64 {
	if up > math.MaxInt64-down {
		return math.MaxInt64
	}
	return up + down
}

func qrDataURL(link string) template.URL {
	if link == "" {
		return ""
	}
	code, err := qr.Encode(link, qr.M)
	if err != nil {
		return ""
	}
	const quiet = 4
	modules := code.Size
	scale := 512 / (modules + 2*quiet)
	if scale < 4 {
		scale = 4
	}
	side := (modules + 2*quiet) * scale
	pix := make([]byte, side*side)
	for y := 0; y < modules; y++ {
		for x := 0; x < modules; x++ {
			if !code.Black(x, y) {
				continue
			}
			for dy := 0; dy < scale; dy++ {
				row := pix[((y+quiet)*scale+dy)*side+(x+quiet)*scale:]
				for dx := 0; dx < scale; dx++ {
					row[dx] = 1
				}
			}
		}
	}
	img := &image.Paletted{
		Pix:     pix,
		Stride:  side,
		Rect:    image.Rect(0, 0, side, side),
		Palette: color.Palette{color.White, color.Black},
	}
	var buf bytes.Buffer
	buf.WriteString("data:image/png;base64,")
	enc := base64.NewEncoder(base64.StdEncoding, &buf)
	if err := png.Encode(enc, img); err != nil {
		_ = enc.Close()
		return ""
	}
	if err := enc.Close(); err != nil {
		return ""
	}
	return template.URL(buf.String())
}

func trafficParts(n int64) (string, string) {
	const (
		gib = 1 << 30
		tib = 1 << 40
	)
	switch {
	case n >= tib:
		return decimal(float64(n) / tib), "ТБ"
	case n >= gib:
		return decimal(float64(n) / gib), "ГБ"
	default:
		return strconv.FormatInt(n/(1<<20), 10), "МБ"
	}
}

func formatBytes(n int64) string {
	value, unit := trafficParts(n)
	return value + " " + unit
}

func decimal(v float64) string {
	s := strconv.FormatFloat(v, 'f', 1, 64)
	s = strings.TrimSuffix(s, ".0")
	return strings.Replace(s, ".", ",", 1)
}
