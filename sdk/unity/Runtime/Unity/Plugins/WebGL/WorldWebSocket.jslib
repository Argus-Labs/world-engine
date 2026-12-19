mergeInto(LibraryManager.library, {
  $WorldWS: {
    nextId: 1,
    sockets: {}
  },

  WorldWS_Connect__deps: ['$WorldWS'],
  WorldWS_Connect: function (urlPtr, onOpen, onMsg, onClose) {
    var id = WorldWS.nextId++;
    var ws = new WebSocket(UTF8ToString(urlPtr));
    ws.binaryType = 'arraybuffer';
    WorldWS.sockets[id] = ws;

    ws.onopen = function () {
      {{{ makeDynCall('vi', 'onOpen') }}}(id);
    };

    ws.onmessage = function (ev) {
      if (!(ev.data instanceof ArrayBuffer)) return;
      var bytes = new Uint8Array(ev.data);
      var ptr = _malloc(bytes.length);
      HEAPU8.set(bytes, ptr);
      try {
        {{{ makeDynCall('viii', 'onMsg') }}}(id, ptr, bytes.length);
      } finally {
        _free(ptr);
      }
    };

    ws.onclose = function (ev) {
      delete WorldWS.sockets[id];
      var reason = ev.reason || '';
      var len = lengthBytesUTF8(reason) + 1;
      var ptr = _malloc(len);
      stringToUTF8(reason, ptr, len);
      try {
        {{{ makeDynCall('viii', 'onClose') }}}(id, ev.code || 1006, ptr);
      } finally {
        _free(ptr);
      }
    };

    return id;
  },

  WorldWS_Send__deps: ['$WorldWS'],
  WorldWS_Send: function (id, dataPtr, len) {
    var ws = WorldWS.sockets[id];
    if (!ws || ws.readyState !== 1) return 0;
    ws.send(HEAPU8.slice(dataPtr, dataPtr + len));
    return 1;
  },

  WorldWS_Close__deps: ['$WorldWS'],
  WorldWS_Close: function (id, code, reasonPtr) {
    var ws = WorldWS.sockets[id];
    if (!ws) return;
    delete WorldWS.sockets[id];
    ws.close(code || 1000, reasonPtr ? UTF8ToString(reasonPtr) : '');
  }
});
