// 讓同一份介面網頁在一般瀏覽器（與 Mac 的薄視窗）裡跑：網頁原本對 WebView2 的 window.chrome.webview 收送訊息，
// 這裡以 WebSocket（/ws）接到 myriagent agent。agent 送來的訊息照 WebView2 的樣子包成 { data } 交給訂閱者。
// 連線斷了每 2 秒重試；重新連上就重新載入網頁（狀態都在 agent，網頁重新要一次 init 最單純）。
(function () {
  'use strict';
  var listeners = [];
  var queue = [];
  var ws = null;
  var everOpen = false;
  var disconnectNotice = false;
  var reconnectPaused = false;
  var uploadToken = null;
  var pendingUploads = Object.create(null);

  function url() {
    return (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws';
  }

  function deliver(data) {
    for (var i = 0; i < listeners.length; i++) {
      try { listeners[i]({ data: data }); } catch (e) { console.error(e); }
    }
  }

  function connect() {
    var sock = new WebSocket(url());
    ws = sock;
    sock.onopen = function () {
      if (everOpen) {
        reconnectPaused = true;
        // 重載前保存斷線期間打的字；存不下時留在原頁，讓使用者先複製草稿。
        var saved = false;
        try { saved = typeof window.myriagentBeforeReload === 'function' && window.myriagentBeforeReload() === true; } catch (e) { console.error(e); }
        if (saved) location.reload();
        else deliver({ type: 'toast', level: 'error', text: '無法保存草稿或表單，已暫停重新載入。請先複製文字、記下表單選項並保留原始附件，再重新載入頁面（Mac：Cmd+R）' });
        return;
      }
      everOpen = true;
      var pending = queue.splice(0);
      for (var i = 0; i < pending.length; i++) sock.send(JSON.stringify(pending[i]));
    };
    sock.onmessage = function (e) {
      var data;
      try { data = JSON.parse(e.data); } catch (err) { return; }
      if (data && data.type === 'localBridge') { uploadToken = data.uploadToken || null; return; }
      if (data && data.type === 'nativeNotify') { nativeNotify(data); return; }
      deliver(data);
    };
    sock.onclose = function () {
      ws = null;
      uploadToken = null;
      setTimeout(connect, 2000);
    };
  }

  // 系統通知：Mac 的視窗程式（WKWebView）交給它發；一般瀏覽器用 Notification API（要使用者允許過）
  function nativeNotify(d) {
    var mh = window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.myriagent;
    if (mh) { mh.postMessage({ kind: 'notify', title: d.title || '', body: d.body || '', conversationId: d.conversationId || null }); return; }
    if (typeof Notification === 'undefined') return;
    if (Notification.permission === 'granted') {
      var n = new Notification(d.title || 'Clode Myriagent', { body: d.body || '' });
      n.onclick = function () { window.focus(); if (d.conversationId) window.myriagentFocus(d.conversationId); };
    } else if (Notification.permission === 'default') {
      Notification.requestPermission();
    }
  }

  // 點了通知：切到那個對話（照宿主的 focusConversation 交給網頁）
  window.myriagentFocus = function (id) { deliver({ type: 'focusConversation', conversationId: id }); };

  window.chrome = window.chrome || {};
  window.chrome.webview = {
    localFileUploads: true,
    postMessage: function (msg) {
      if (msg && msg.cmd === 'send' && pendingUploads[msg.conversationId]) {
        deliver({ type: 'toast', level: 'error', text: '附件還在上傳中，請稍候再送出' });
        return false;
      }
      if (ws && ws.readyState === 1 && !reconnectPaused) ws.send(JSON.stringify(msg));
      else if (!everOpen) queue.push(msg);
      else {
        // 重連後會重載頁面，這時排入佇列的指令不會再送出；回 false 讓輸入框保留文字。
        if (!disconnectNotice) {
          disconnectNotice = true;
          deliver({ type: 'toast', level: 'error', text: reconnectPaused ? '這次操作沒有送出。請先保留未送出的內容，再重新載入頁面（Mac：Cmd+R）' : '連線已中斷，請等重新連線後再試；這次操作沒有送出' });
        }
        return false;
      }
    },
    // File 沒有磁碟路徑時直接傳內容；伺服器只接受目前這個檢視的附件上傳。
    postMessageWithAdditionalObjects: function (msg, files) {
      if (!msg || msg.cmd !== 'addFiles' || !uploadToken || !ws || ws.readyState !== 1 || reconnectPaused) return false;
      var list = Array.from(files || []);
      if (!list.length || list.length > 20) return false;
      var body = new FormData();
      body.append('command', JSON.stringify({ cmd: 'addFiles', conversationId: msg.conversationId, fileCount: list.length }));
      for (var i = 0; i < list.length; i++) body.append('files', list[i], list[i].name || '附件');
      var id = msg.conversationId;
      pendingUploads[id] = (pendingUploads[id] || 0) + 1;
      Promise.resolve().then(function () { return fetch('/local-upload', { method: 'POST', credentials: 'same-origin', headers: { 'X-Myriagent-Upload': uploadToken }, body: body }); })
        .then(function (response) {
          return response.json().then(function (result) { if (!response.ok) throw new Error(result.error || '檔案上傳失敗'); });
        })
        .catch(function (err) { deliver({ type: 'toast', level: 'error', text: '附加檔案失敗：' + (err.message || '連線中斷') }); })
        .finally(function () { if (--pendingUploads[id] === 0) delete pendingUploads[id]; });
      return true;
    },
    addEventListener: function (type, fn) { if (type === 'message' && typeof fn === 'function') listeners.push(fn); },
    removeEventListener: function (type, fn) {
      if (type !== 'message') return;
      var i = listeners.indexOf(fn);
      if (i >= 0) listeners.splice(i, 1);
    },
  };
  connect();
})();
