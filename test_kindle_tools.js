"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");
const source = fs.readFileSync(__dirname + "/ui/app.js", "utf8");
const init = '  document.addEventListener("DOMContentLoaded", boot);';
const elements = {}, requests = [], timers = [], notices = [];
function element(id) {
  return elements[id] || (elements[id] = {
    id, style: {}, className: "hidden", clientHeight: 1403, clientWidth: 1152, scrollWidth: 1152,
    setAttribute(k,v) { this[k] = v; }, getAttribute() { return null; }, getElementsByTagName() { return []; },
    getElementsByClassName() {
      return id === "epub-aa-panel" ? [element("aa-size-inc"), element("aa-size-dec")] : [];
    }
  });
}
const events = {}, classes = new Set();
const root = {classList: {
  add: name => classes.add(name), remove: name => classes.delete(name),
  contains: name => classes.has(name)
}};
const context = {
  window: {location: {protocol: "file:"}, addEventListener(name,fn) { (events[name] ||= []).push(fn); }},
  document: {documentElement: root, getElementById: element, addEventListener(name,fn) {
    (events[name] ||= []).push(fn);
  }},
  setTimeout(fn) { timers.push(fn); }, clearTimeout() {},
  requests, notices
};
vm.runInNewContext(source.replace(init, `
  apiReq = function(method, url, data, reply) {
    var request = {method,url,data,reply,abort:function(){this.aborted=true;reply("cancelled");}};
    requests.push(request);
    return request;
  };
  showToast = function(msg) { notices.push(msg); };
  wireEvents();
  globalThis.reader = {searchText,openBookModal,closeBookModal,renderSettingsView,metrics,catchUp,rankBooks,nextVolume,workForm,checkJobs,resetAccountView,readerFullscreen,appState,epubState,runBatch,settingsTools,beginReading,estimate,
    setOfflineIndicator,paragraphMark,recordReading,getReading: function(){return reading;}};
`), context);
const r = context.reader;
r.appState.readerMode = "epub";
const state = r.epubState;
state.prefs = {fontSize:40, lineHeight:1.6};
state.chapterData = {title:"Test",startPct:0,endPct:10};
for (const size of [44,48,44,40,36]) {
  element(size > state.prefs.fontSize ? "aa-size-inc" : "aa-size-dec").onclick();
  const saved = requests.shift();
  assert.equal(saved.data.fontSize, size);
  const style = element("epub-columns").style;
  assert.equal(style.fontSize, size + "px");
  assert.equal(parseInt(style.height) % parseInt(style.lineHeight), 0);
  assert.ok(parseInt(style.height) <= 1395);
}
element("epub-night").onclick();
assert.equal(requests.shift().data.night, true);
assert.match(element("epub-view").className, /night/);
r.beginReading({fileId:8});
requests.shift().reply(null, {items:[]});
for (let i=0;i<2;i++) {
  r.getReading().started = Date.now()-30000;
  r.recordReading(true);
  assert.equal(requests.shift().data.pages, 1);
}
assert.match(r.estimate(4,5), /Cap. 2 min · Libro/);
r.getReading().started = Date.now()-600000;
r.recordReading(true);
assert.equal(requests.length,0);
const p = {nodeType:1, textContent:"Prueba", parentNode:element("epub-columns")};
const t = {nodeType:3,nodeValue:p.textContent,parentNode:p};
context.document.createTreeWalker = function() {
  let first = t;
  return {nextNode(){const n=first;first=null;return n;}};
};
assert.equal(r.paragraphMark(p).cfi,"epubcfi(/6/2!/4/2,/1:0,/1:6)");
r.appState.readerMode = null;
r.appState.tab = "settings";
r.runBatch([{fileId:1,supported:true},{fileId:2,supported:true,downloaded:true},{fileId:3,supported:true}]);
let first = requests.shift();
assert.equal(first.data.fileId,1);
assert.equal(requests.length,0);
first.reply(null,{});
requests.shift().reply(null,{done:true});
const next = requests.shift();
assert.equal(next.data.fileId,3);
next.reply("failed");
assert.match(notices.pop(), /1 descargado · 1 error/);
r.settingsTools();
requests.shift().reply(null,{today:{seconds:60,pages:3},week:{seconds:300,pages:10}});
assert.match(element("reading-stats").textContent,/5 min · 10 páginas/);
element("check-update").onclick();
requests.shift().reply(null,{available:true,latest:"v1.3.0",size:5000});
assert.equal(requests.length,0);
element("check-update").onclick();
const install = requests.shift();
assert.equal(install.url,"/api/update?version=v1.3.0");
assert.equal(install.method, "POST");
install.reply("Sin conexión");
assert.equal(element("update-status").textContent, "Sin conexión");
element("check-update").onclick();
const retry = requests.shift();
assert.equal(retry.method, "GET");
retry.reply(null,{current:"v1.2.1",latest:"v1.1.0",available:false});
assert.equal(element("update-status").textContent,"Instalada v1.2.1 · Publicada v1.1.0");
assert.equal(element("check-update").textContent,"Buscar actualización");
element("check-update").onclick();
requests.shift().reply(null,{current:"v1.2.1",latest:"v1.2.1",available:false});
assert.equal(element("update-status").textContent,"Al día · v1.2.1");
r.setOfflineIndicator(false,"HTTP 401: refused");
assert.match(element("offline-pill").textContent,/Sesión/);
assert.equal(timers.length,0);
r.setOfflineIndicator(false,"network");
assert.equal(timers.length,1);
console.log("Typography, night mode, reading stats, highlights, batch, OTA and retry OK");

let blurred = 0;
const click = {target:{tagName:"BUTTON",blur(){blurred++;}}};
events.touchstart[0]();
events.click[0](click);
assert.equal(blurred,1);
events.keydown[0]();
events.click[0](click);
assert.equal(blurred,1,"keyboard focus remains visible");
r.readerFullscreen(true); // no native support
root.webkitRequestFullScreen = function(){context.document.webkitCurrentFullScreenElement=this;};
context.document.webkitCancelFullScreen = function(){this.webkitCurrentFullScreenElement=null;};
for (const mode of ["epub","pdf"]) {
  r.appState.readerMode = mode;
  element(mode+"-tap-center").onclick();
  assert.doesNotMatch(element(mode+"-hud-top").className,/hidden/);
  element(mode==="epub" ? "epub-aa-close" : "pdf-opt-close").onclick();
  assert.match(element(mode+"-hud-top").className,/hidden/);
  assert.equal(context.document.webkitCurrentFullScreenElement,root);
  r.readerFullscreen(false);
  assert.equal(context.document.webkitCurrentFullScreenElement,null);
}
root.requestFullscreen = function(){throw new Error("unsupported");};
assert.doesNotThrow(()=>r.readerFullscreen(true));
console.log("Touch focus, toolbar dismissal and fullscreen fallback OK");

r.appState.readerMode = null;
const content = element("content");
element("btn-settings-top").onclick();
requests.shift().reply(null, {hasToken:true, serverUrl:"example.org"});
assert.match(content.innerHTML,/id="cfg-account" class="hidden"/);
requests.shift().reply("skip stats");
element("cfg-account-toggle").onclick();
assert.equal(element("cfg-account").className, "");
element("cfg-account-toggle").onclick();
assert.equal(element("cfg-account").className, "hidden");
Object.assign(content, {clientHeight:1000, scrollHeight:2200, scrollTop:0});
function emit(name, event) {
  for (const fn of events[name]) fn(event);
}
function flick(panel, dy, nativeDistance = 0, dx = 0) {
  emit("touchstart", {target:panel, touches:[{clientX:200,clientY:600}]});
  panel.scrollTop += nativeDistance;
  emit("touchend", {changedTouches:[{clientX:200+dx, clientY:600+dy}]});
}
function wheel(delta) {
  emit("mousewheel", {wheelDeltaY:delta, preventDefault(){}});
}
flick(content,-10);
assert.equal(content.scrollTop,0);
flick(content,-150,100);
assert.equal(content.scrollTop,450);
flick(content,-100,390);
assert.equal(content.scrollTop,840, "native momentum should not be reversed");
flick(content,-400);
assert.equal(content.scrollTop,1200);
wheel(120);
assert.equal(content.scrollTop,380);
element("btn-cfg-lock-toggle").onclick();
requests.shift().reply(null,{lockscreen:{enabled:true}});
assert.equal(content.scrollTop,380);
assert.equal(requests.length,0,"no full reload on lockscreen toggle");
flick(content,200);
assert.equal(content.scrollTop,0);
for (const mode of ["epub","pdf"]) {
  r.appState.readerMode = mode;
  const panel = element(mode+"-toc-panel");
  Object.assign(panel,{className:"reader-drawer",clientHeight:1000,scrollHeight:2400,scrollTop:0});
  flick(panel,0,0,-200);
  assert.equal(panel.scrollTop,0);
  wheel(-120);
  assert.equal(panel.scrollTop,820);
  flick(panel,100);
  assert.equal(panel.scrollTop,520);
  panel.className = "reader-drawer hidden";
}
r.appState.readerMode = null;
element("detail-modal").className = "modal";
const desc = element("detail-desc");
Object.assign(desc,{clientHeight:250,scrollHeight:1000,scrollTop:0});
flick(desc,-100);
assert.equal(desc.scrollTop,220);
assert.equal(requests.length,0);
console.log("Settings, flick distance, physical buttons, TOC and nested scrolling OK");
r.workForm({title:"Libro"},()=>{});
element("workTitle").value="Libro";
element("workAuthor").value="Ana";
element("lang").value="es";
element("fmt").value="epub";
element("check").onclick();
const check=requests.shift();
assert.equal(check.data.op,"check");
assert.equal(check.data.work.preferredFormats[0],"epub");
check.reply(null,[{alreadySubscribed:true}]);
assert.match(element("content").innerHTML,/Ya sigues/);
assert.doesNotMatch(element("content").innerHTML,/Confirmar petición/);
r.checkJobs();
requests.shift().reply(null,{scope:"user",data:{jobs:[3]}});
requests.shift().reply(null,{items:[{id:3,status:"available",matchedBookId:7}],total:1});
requests.shift().reply(null,{online:true,book:{id:7,fileId:42,supported:true}});
const auto=requests.shift();
assert.equal(auto.data.scope,"user");
auto.reply(null,{alreadyDownloaded:true});
const finished = requests.shift();
assert.equal(finished.data.op,"finishedJob");
finished.reply(null,{data:{jobs:[]}});
r.checkJobs();
requests.shift().reply(null,{scope:"user",data:{jobs:[3]}});
requests.shift().reply(null,{items:[{id:3,status:"available",matchedBookId:7}],total:1});
requests.shift().reply(null,{online:true,book:{id:7,supported:true}});
assert.equal(requests.length,0);
r.checkJobs();
const previousAccount = requests.shift();
assert.equal(previousAccount.data.op,"desk","a missing file must not block later jobs");
r.resetAccountView();
r.checkJobs();
previousAccount.reply(null,{scope:"old",data:{jobs:[3]}});
r.checkJobs();
assert.equal(requests.length,1,"an old account must not resume a job or release the new job");
requests.shift().reply(null,{scope:"user",data:{jobs:[]}});
const results=[];
r.runBatch([{supported:true}],ok=>results.push(ok));
r.runBatch([{fileId:5,supported:true}],ok=>results.push(ok));
const oldDownload = requests.shift();
r.resetAccountView();
r.runBatch([{fileId:6,supported:true}],ok=>results.push(ok));
r.runBatch([{fileId:7,supported:true}],ok=>results.push(ok));
oldDownload.reply(null,{alreadyDownloaded:true});
requests.shift().reply(null,{});
requests.shift().reply("error temporal");
timers.pop()();
const lastPoll = requests.shift();
assert.equal(lastPoll.url,"/api/download/6/status");
lastPoll.reply(null,{done:true});
assert.deepEqual(results,[false,false,true]);
assert.equal(requests.length,0);
console.log("Missing files, concurrent queues, account changes and intermittent polling OK");
console.log("Duplicate requests and scoped Kindle downloads OK");
const saga={seriesName:"Saga",seriesIndex:"1"};
assert.equal(r.nextVolume(null,saga),null);
assert.equal(r.nextVolume([{...saga,seriesIndex:3}],saga),null);
assert.equal(r.nextVolume([{...saga,seriesIndex:2}],saga).seriesIndex,2);
const picks=r.rankBooks([{id:1,authors:["Ana"],progress:2}],[
  {id:1,authors:["Ana"]},{id:2,authors:["Ana"]},{id:3,genres:["Aventura"]},{id:4,readStatus:"read",genres:["Aventura"]}
],["aventura"]);
assert.equal(picks.length,2);
assert.equal(picks[0].book.id,3);
console.log("Series gaps, favourites and unread recommendations OK");
const metrics=r.metrics({date:"2026-01-02",days:{"2026-01-01":{seconds:600,pages:10},"2025-12-31":{seconds:300,pages:5}}},[{date:"2025-12-31"},{date:"2026-01-01"}]);
assert.equal(metrics.streak,2);
assert.equal(metrics.month,1);
assert.equal(metrics.year,1);
assert.equal(metrics.rate,60);
r.catchUp();r.catchUp();
assert.equal(requests.length,1);
requests.shift().reply(null,{hasAuth:true,pendingSync:2});
const flush=requests.shift();
assert.equal(flush.url,"/api/sync/flush");
flush.reply(null,{pendingSync:0});
assert.equal(requests.length,0);
console.log("Calendar, reading speed, goals and deduplicated reconnect sync OK");

r.renderSettingsView();
const config = requests.shift();
assert.equal(config.url, "/api/config");
config.reply(null, {hasToken: true, serverUrl: "https://example.org"});
for (const name of ["system", "server", "cover"]) {
  element("open-" + name).onclick();
  assert.equal(element(name + "-card").className, "settings-card");
  assert.equal(element("settings-menu").className, "paper hidden");
  element("return-settings").onclick();
  assert.equal(element(name + "-card").className, "settings-card hidden");
  assert.equal(element("settings-menu").className, "paper");
}
console.log("Settings navigation OK");
assert.equal(requests.shift().url, "/api/stats");
r.appState.libraries = [{id:9}];
r.appState.heroList = [{id:41}];
r.appState.libCollectionId = 4;
element("cfg-check").onclick();
const verify = requests.shift();
assert.equal(verify.url, "/api/config");
assert.equal(JSON.stringify(verify.data), '{"testAuth":true}');
verify.reply(null,{user:{username:"test"},hasRefreshToken:false});
assert.match(element("cfg-status").textContent, /verificada/);
assert.match(element("cfg-status").textContent, /renovar la sesión/);
element("cfg-check").onclick();
requests.shift().reply(null,{user:{username:"test"},hasRefreshToken:true});
assert.doesNotMatch(element("cfg-status").textContent, /renovar la sesión/);
assert.equal(r.appState.libCollectionId,4);
element("btn-cfg-logout").onclick();
requests.shift().reply("No se pudo guardar");
assert.equal(r.appState.heroList.length,1);
assert.match(element("cfg-status").textContent,/No se pudo guardar/);
element("btn-cfg-logout").onclick();
requests.shift().reply(null,{ok:true});
assert.equal(r.appState.heroList.length,0);
assert.equal(r.appState.libraries.length,0);
assert.equal(r.appState.libCollectionId,0);
assert.equal(requests.shift().url,"/api/config");
console.log("Account checks, failed logout and catalog reset OK");
const book={id:1,fileId:12,scope:"original",format:"pdf",title:"Manual",description:"Ficha",supported:true};
r.openBookModal(book,true);
const post=requests.shift();
assert.equal(post.data.scope,"original");
r.closeBookModal();
post.reply(null,{alreadyDownloaded:true});
assert.equal(requests.length,0,"closed sheet must not launch reader on late response");
r.openBookModal(book,true);
requests.shift().reply(null,{active:true});
const oldStatus=requests.shift();
r.openBookModal({...book,id:2,fileId:20,downloaded:true});
oldStatus.reply(null,{done:true});
assert.equal(requests.length,0,"late poll from another download opened reader");
element("detail-delete-btn").onclick();
assert.equal(requests.length,0);
element("delete-cancel").onclick();
assert.equal(element("delete-confirm").className,"hidden");
element("detail-delete-btn").onclick();
element("delete-confirm-btn").onclick();
const remove=requests.shift();
assert.equal(remove.method,"DELETE");
assert.equal(remove.url,"/api/local/20?bookId=2&scope=original");
remove.reply("no guardado");
assert.equal(element("delete-confirm-btn").disabled,false);
r.closeBookModal();
r.openBookModal(book,true);
requests.shift().reply(null,{active:true});
requests.shift().reply(null,{active:false,done:false});
assert.match(element("detail-dl-text").textContent,/interrumpida/);
assert.equal(element("detail-primary-btn").disabled,false);
console.log("Late downloads, interrupted transfers and removal confirmation OK");
r.appState.readerMode="epub";
r.epubState.book={fileId:7};
r.searchText("texto");
const findRequest=requests.shift();
assert.match(findRequest.url,/op=find&file=7/);
element("stop").onclick();
assert.equal(findRequest.aborted,true);
findRequest.reply(null,{next:6,total:12,hits:[]});
assert.match(element("reader-tools").innerHTML,/Buscar en este libro/);
r.searchText("texto");
requests.shift().reply(null,{next:0,total:12,hits:[]});
assert.match(notices.pop(),/Búsqueda incompleta/);
assert.equal(requests.length,0);
console.log("Search cancellation and stalled pagination OK");
