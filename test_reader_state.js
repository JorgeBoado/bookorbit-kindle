"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");
const source = fs.readFileSync(__dirname + "/ui/app.js", "utf8");
const init = '  document.addEventListener("DOMContentLoaded", boot);';
const transport = { window: {location:{protocol:"file:"}}, document: {}, XMLHttpRequest: function () {
  transport.xhr = this;
  this.open = this.send = this.setRequestHeader = function(){};
} };
vm.runInNewContext(source.replace(init, "globalThis.send = apiReq;"),transport);
for (const [status,responseText,error] of [[0,"",true],[200,"",true],[200,"null",true],[200,"<html>",true],[200,"{}",false],[204,"",false]]) {
  const calls = [];
  const xhr = transport.send("GET","/api/test",null,(err,data)=>calls.push({err,data}));
  assert.equal(xhr,transport.xhr);
  Object.assign(xhr,{status,responseText,readyState:4});
  xhr.onreadystatechange();
  xhr.onerror();
  assert.equal(calls.length,1);
  assert.equal(!!calls[0].err,error);
}
console.log("Incomplete local API responses fail once and never report success");
let reason;
transport.send("GET","/api/test",null,err=>{reason=err;});
Object.assign(transport.xhr,{status:403,responseText:"local reader session required\n",readyState:4});
transport.xhr.onreadystatechange();
assert.match(reason,/sesión local del Kindle/);
for (const op of ["open","send"]) {
  const calls = [];
  transport.XMLHttpRequest = function () {
    this.open = this.send = function(){};
    this[op] = function(){ throw new Error("offline"); };
  };
  transport.send("GET","/api/test",null,err=>calls.push(err));
  assert.equal(calls.length,1);
  assert.match(calls[0],/bookorbitd local/);
}
console.log("Stale local session and synchronous connection failures are recoverable");

const requests = [], notices = [];
const context = {
  window: {location: {protocol: "file:"}},
  document: {getElementById() {return {removeAttribute() {}};}},
  requests, notices
};
vm.runInNewContext(source.replace(init, `
  apiReq = function(method, url, data, reply) { requests.push({url, data, reply}); };
  globalThis.readerActions = {openReader,closeReaderIfOpen};
  showToast = function(msg) { notices.push(msg); };
  setActiveTab = updateSyncBadge = function() {};
  appState.tab = "downloads";
  globalThis.reader = {setupKindleChrome,appState,epubState,openEpubReader,openPdfReader, closePdfReader, pdfState, flushPendingSync};
`), context);
const reader = context.reader;
reader.pdfState.meta = {pageCount: 90};
reader.pdfState.page = 65;
reader.openPdfReader({fileId: 2});
const delayed = requests.shift();
reader.closePdfReader();
assert.equal(requests.length, 0, "Closing during load saved the previous PDF's page");
reader.openPdfReader({fileId: 3});
const current = requests.shift();
delayed.reply("old error");
assert.equal(notices.length, 0, "A stale error closed a different book");
current.reply("current error");
assert.equal(notices.length, 1);
assert.equal(requests.length, 0, "Failed PDF open wrote progress");
for (const format of ["epub","pdf"]) {
  context.readerActions.openReader({id:9,fileId:12,format});
  const marks=requests.shift(), meta=requests.shift();
  assert.match(marks.url,/marks/);
  assert.match(meta.url,/meta/);
  const state = format==="epub" ? reader.epubState : reader.pdfState;
  state.meta = {};
  if (format==="epub") state.chapterData={startPct:0,endPct:50};
  context.readerActions.closeReaderIfOpen();
  assert.equal(requests.length,0,"opening and immediately closing must not overwrite remote progress");
}
console.log("Unchanged EPUB and PDF positions survive closing during sync");

reader.flushPendingSync(true);
requests.shift().reply(null, {pendingSync: 2, syncedCount: 0});
assert.match(notices.pop(), /2 pendientes/);
reader.flushPendingSync(true);
requests.shift().reply(null, {pendingSync: 0, syncedCount: 0});
assert.match(notices.pop(), /Todo sincronizado/);
console.log("PDF open/close, delayed responses and sync notices OK");

const listeners = {};
let closeHandling;
context.window.kindle = {
  chrome: {isDecanterChromeEnabled: true},
  messaging: {
    receiveMessage(name, callback) {
      assert.ok(!listeners[name], "only register each Kindle handler once");
      listeners[name] = callback;
    },
    sendMessage(target, event, config) {
      assert.equal(target, "com.lab126.chromebar");
      assert.equal(event, "configureChrome");
      closeHandling = config.topNavBar.buttons.find(b => b.id === "KPP_CLOSE").handling;
    }
  }
};
reader.setupKindleChrome();
assert.equal(closeHandling, "system");
const press = listeners.searchBarButtonSelected;
for (const mode of ["epub", "pdf"]) {
  const state = mode === "epub" ? reader.epubState : reader.pdfState;
  const open = mode === "epub" ? reader.openEpubReader : reader.openPdfReader;
  open({id: 5, fileId: 7});
  const meta = requests.shift();
  assert.equal(closeHandling, "notifyApp");
  reader.setupKindleChrome();
  press("searchBarButtonSelected", "KPP_MORE");
  assert.equal(reader.appState.readerMode, mode);
  state.meta = {};
  if (mode === "epub") state.chapterData = {startPct:0, endPct:20};
  else { state.page = 17; state.totalPages = 50; }
  press("searchBarButtonSelected", mode === "pdf" ? {id:"KPP_CLOSE"} : "KPP_CLOSE");
  const save = requests.shift();
  assert.equal(save.url, "/api/sync/progress?sync=1");
  assert.equal(save.data.fileId, 7);
  assert.equal(save.data.format, mode);
  if (mode === "pdf") assert.equal(save.data.page,17);
  assert.equal(reader.appState.readerMode,null);
  assert.equal(reader.appState.tab,"downloads");
  assert.equal(closeHandling,"system");
  press("searchBarButtonSelected","KPP_CLOSE");
  meta.reply("late response");
  assert.equal(requests.length,0);
}
console.log("Kindle X returns to BookOrbit with progress saved, then restores system close");
