/**
 * Minimal, standards-compliant RFC 6455 WebSocket server socket wrapper using Node.js built-ins only.
 * Supports subprotocol negotiation, masking, fragmentation, ping/pong, close codes, and max payload bounds.
 */
import { createHash } from 'node:crypto';
import { EventEmitter } from 'node:events';

const WS_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';
const DEFAULT_MAX_PAYLOAD_BYTES = 16 * 1024 * 1024;

export function computeWebSocketAccept(key) {
  return createHash('sha1').update(key + WS_GUID).digest('base64');
}

export function encodeServerFrame(opcode, payloadBuf) {
  const payload = Buffer.isBuffer(payloadBuf) ? payloadBuf : Buffer.from(payloadBuf ?? '');
  const len = payload.length;
  let header;
  if (len < 126) {
    header = Buffer.allocUnsafe(2);
    header[0] = 0x80 | (opcode & 0x0f);
    header[1] = len;
  } else if (len <= 0xffff) {
    header = Buffer.allocUnsafe(4);
    header[0] = 0x80 | (opcode & 0x0f);
    header[1] = 126;
    header.writeUInt16BE(len, 2);
  } else {
    header = Buffer.allocUnsafe(10);
    header[0] = 0x80 | (opcode & 0x0f);
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(len), 2);
  }
  return Buffer.concat([header, payload]);
}

export class ServerWebSocket extends EventEmitter {
  constructor(socket, head, opts = {}) {
    super();
    this.socket = socket;
    this.maxPayloadBytes = opts.maxPayloadBytes ?? DEFAULT_MAX_PAYLOAD_BYTES;
    this.readyState = 1; // OPEN
    this._chunks = [];
    this._chunkStart = 0;
    this._headOffset = 0;
    this._bufferedBytes = 0;
    this._fragOpcode = null;
    this._fragChunks = [];
    this._fragBytes = 0;

    socket.on('data', (chunk) => this._onData(chunk));
    socket.on('end', () => {
      if (this.readyState !== 3) {
        this.readyState = 3;
        this._clearBuffers();
        this.emit('close', 1006, '');
      }
      socket.destroy();
    });
    socket.on('error', (err) => {
      if (this.readyState !== 3) {
        this.emit('error', err);
      }
      this._clearBuffers();
      socket.destroy();
    });
    socket.on('close', () => {
      if (this.readyState !== 3) {
        this.readyState = 3;
        this._clearBuffers();
        this.emit('close', 1006, '');
      }
    });

    if (head && head.length > 0) {
      this._onData(head);
    }
  }

  _clearBuffers() {
    this._chunks = [];
    this._chunkStart = 0;
    this._headOffset = 0;
    this._bufferedBytes = 0;
    this._fragOpcode = null;
    this._fragChunks = [];
    this._fragBytes = 0;
  }

  _peekByte(index) {
    let remaining = index;
    for (let i = this._chunkStart; i < this._chunks.length; i += 1) {
      const buf = this._chunks[i];
      const start = i === this._chunkStart ? this._headOffset : 0;
      const avail = buf.length - start;
      if (remaining < avail) {
        return buf[start + remaining];
      }
      remaining -= avail;
    }
    return 0;
  }

  _readBytesInto(target, offset, length) {
    let written = 0;
    let skip = offset;
    for (let i = this._chunkStart; i < this._chunks.length && written < length; i += 1) {
      const buf = this._chunks[i];
      const start = i === this._chunkStart ? this._headOffset : 0;
      const avail = buf.length - start;
      if (skip >= avail) {
        skip -= avail;
        continue;
      }
      const copyStart = start + skip;
      const toCopy = Math.min(avail - skip, length - written);
      buf.copy(target, written, copyStart, copyStart + toCopy);
      written += toCopy;
      skip = 0;
    }
  }

  _consume(count) {
    let remaining = count;
    this._bufferedBytes -= count;
    while (remaining > 0 && this._chunkStart < this._chunks.length) {
      const head = this._chunks[this._chunkStart];
      const avail = head.length - this._headOffset;
      if (remaining < avail) {
        this._headOffset += remaining;
        return;
      }
      remaining -= avail;
      this._chunks[this._chunkStart] = null;
      this._chunkStart += 1;
      this._headOffset = 0;
    }
    if (this._chunkStart >= this._chunks.length) {
      this._chunks = [];
      this._chunkStart = 0;
    } else if (this._chunkStart >= 64 && this._chunkStart * 2 >= this._chunks.length) {
      this._chunks = this._chunks.slice(this._chunkStart);
      this._chunkStart = 0;
    }
  }

  sendText(text) {
    if (this.readyState !== 1) return false;
    const frame = encodeServerFrame(0x1, Buffer.from(String(text), 'utf8'));
    this.socket.write(frame);
    return true;
  }

  ping(payload = '') {
    if (this.readyState !== 1) return false;
    this.socket.write(encodeServerFrame(0x9, Buffer.from(payload)));
    return true;
  }

  close(code = 1000, reason = '') {
    if (this.readyState >= 2) return;
    this.readyState = 2;
    this._clearBuffers();
    const reasonBuf = Buffer.from(String(reason).slice(0, 120), 'utf8');
    const body = Buffer.allocUnsafe(2 + reasonBuf.length);
    body.writeUInt16BE(code, 0);
    reasonBuf.copy(body, 2);
    try {
      this.socket.end(encodeServerFrame(0x8, body));
      const fallback = setTimeout(() => this.socket.destroy(), 200);
      fallback.unref?.();
      this.socket.once?.('close', () => clearTimeout(fallback));
    } catch {
      this.socket.destroy();
    }
    this.readyState = 3;
    this.emit('close', code, reason);
  }

  _onData(chunk) {
    if (!chunk || chunk.length === 0 || this.readyState >= 2) return;
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
    this._chunks.push(buf);
    this._bufferedBytes += buf.length;

    while (this.readyState === 1 && this._bufferedBytes >= 2) {
      const b0 = this._peekByte(0);
      const b1 = this._peekByte(1);
      const fin = (b0 & 0x80) !== 0;
      const opcode = b0 & 0x0f;
      const masked = (b1 & 0x80) !== 0;
      let payloadLen = b1 & 0x7f;
      let offset = 2;

      if (payloadLen === 126) {
        if (this._bufferedBytes < 4) return;
        payloadLen = (this._peekByte(2) << 8) | this._peekByte(3);
        offset = 4;
      } else if (payloadLen === 127) {
        if (this._bufferedBytes < 10) return;
        const lenBuf = Buffer.allocUnsafe(8);
        this._readBytesInto(lenBuf, 2, 8);
        const bigLen = lenBuf.readBigUInt64BE(0);
        if (bigLen > BigInt(this.maxPayloadBytes)) {
          this.close(1009, 'frame too large');
          return;
        }
        payloadLen = Number(bigLen);
        offset = 10;
      }

      if (payloadLen > this.maxPayloadBytes) {
        this.close(1009, 'frame too large');
        return;
      }

      if (!masked) {
        // RFC 6455 section 5.1: client-to-server frames MUST be masked.
        this.close(1002, 'client frame must be masked');
        return;
      }

      const frameBytes = offset + 4 + payloadLen;
      if (this._bufferedBytes < frameBytes) return;

      const maskKey = Buffer.allocUnsafe(4);
      this._readBytesInto(maskKey, offset, 4);

      const payload = Buffer.allocUnsafe(payloadLen);
      if (payloadLen > 0) {
        this._readBytesInto(payload, offset + 4, payloadLen);
      }
      this._consume(frameBytes);

      const m0 = maskKey[0];
      const m1 = maskKey[1];
      const m2 = maskKey[2];
      const m3 = maskKey[3];
      let i = 0;
      const limit4 = payloadLen - 3;
      for (; i < limit4; i += 4) {
        payload[i] ^= m0;
        payload[i + 1] ^= m1;
        payload[i + 2] ^= m2;
        payload[i + 3] ^= m3;
      }
      for (; i < payloadLen; i += 1) {
        payload[i] ^= maskKey[i & 3];
      }

      if (!this._handleFrame(fin, opcode, payload)) return;
    }
  }

  _handleFrame(fin, opcode, payload) {
    // Control frames (0x8 close, 0x9 ping, 0xA pong)
    if (opcode === 0x8) {
      const code = payload.length >= 2 ? payload.readUInt16BE(0) : 1005;
      const reason = payload.length > 2 ? payload.subarray(2).toString('utf8') : '';
      this.close(code, reason);
      return false;
    }
    if (opcode === 0x9) {
      if (this.readyState === 1) {
        this.socket.write(encodeServerFrame(0xA, payload));
      }
      return true;
    }
    if (opcode === 0xA) {
      this.emit('pong', payload);
      return true;
    }

    if (opcode === 0x1 || opcode === 0x2) {
      if (fin) {
        this._emitPayload(opcode, payload);
      } else {
        this._fragOpcode = opcode;
        this._fragChunks = [payload];
        this._fragBytes = payload.length;
      }
      return true;
    }

    if (opcode === 0x0) {
      if (this._fragOpcode === null) {
        this.close(1002, 'unexpected continuation frame');
        return false;
      }
      this._fragBytes += payload.length;
      if (this._fragBytes > this.maxPayloadBytes) {
        this.close(1009, 'message too large');
        return false;
      }
      this._fragChunks.push(payload);
      if (fin) {
        const merged = Buffer.concat(this._fragChunks, this._fragBytes);
        const op = this._fragOpcode;
        this._fragOpcode = null;
        this._fragChunks = [];
        this._fragBytes = 0;
        this._emitPayload(op, merged);
      }
      return true;
    }

    this.close(1002, 'unsupported opcode');
    return false;
  }

  _emitPayload(opcode, payload) {
    if (opcode === 0x1) {
      this.emit('message', payload.toString('utf8'), false);
    } else {
      this.emit('message', payload, true);
    }
  }
}

/**
 * Complete an RFC 6455 HTTP/1.1 upgrade handshake on a raw Node Duplex socket.
 */
export function acceptWebSocketUpgrade(req, socket, head, opts = {}) {
  const key = req.headers['sec-websocket-key'];
  if (typeof key !== 'string' || key.trim().length === 0) {
    socket.write('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n');
    socket.destroy();
    return null;
  }
  const accept = computeWebSocketAccept(key.trim());
  const headers = [
    'HTTP/1.1 101 Switching Protocols',
    'Upgrade: websocket',
    'Connection: Upgrade',
    `Sec-WebSocket-Accept: ${accept}`,
  ];
  if (opts.selectedProtocol) {
    headers.push(`Sec-WebSocket-Protocol: ${opts.selectedProtocol}`);
  }
  headers.push('', '');
  socket.write(headers.join('\r\n'));
  return new ServerWebSocket(socket, head, opts);
}
