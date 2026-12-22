const enum WsParseState {
  HttpHeader = 0,
  Byte0 = 1,
  Byte1 = 2,
  ExtLen = 3,
  Mask = 4,
  Payload = 5,
  Disabled = 6,
}

/**
 * Passively parses RFC 6455 frame headers on a raw TCP WebSocket tunnel to distinguish
 * real data frames (text/binary/continuation, opcode < 0x8) from transport keepalive
 * control frames (close 0x8, ping 0x9, pong 0xA). Never mutates the stream.
 */
export class WsFrameActivityTracker {
  private state: WsParseState;
  private readonly httpLineBuf = Buffer.alloc(16);
  private httpLineLen = 0;
  private crlfMatched = 0;
  private currentIsData = false;
  private maskRem = 0;
  private extLenRem = 0;
  private payloadRem = 0n;

  constructor(skipHttpResponseHeader: boolean) {
    this.state = skipHttpResponseHeader ? WsParseState.HttpHeader : WsParseState.Byte0;
  }

  feed(data: Uint8Array): boolean {
    let activity = false;
    let i = 0;
    while (i < data.length) {
      switch (this.state) {
        case WsParseState.Disabled:
          return activity;

        case WsParseState.HttpHeader: {
          const b = data[i++];
          if (this.httpLineLen < this.httpLineBuf.length) {
            this.httpLineBuf[this.httpLineLen++] = b;
          }
          if (this.crlfMatched === 0) {
            if (b === 0x0d) this.crlfMatched = 1;
          } else if (this.crlfMatched === 1) {
            if (b === 0x0a) this.crlfMatched = 2;
            else if (b === 0x0d) this.crlfMatched = 1;
            else this.crlfMatched = 0;
          } else if (this.crlfMatched === 2) {
            if (b === 0x0d) this.crlfMatched = 3;
            else this.crlfMatched = 0;
          } else if (this.crlfMatched === 3) {
            if (b === 0x0a) {
              const prefix = this.httpLineBuf.subarray(0, this.httpLineLen).toString('latin1');
              if (prefix.startsWith('HTTP/') && prefix.includes(' 101')) {
                this.state = WsParseState.Byte0;
              } else {
                this.state = WsParseState.Disabled;
              }
            } else if (b === 0x0d) {
              this.crlfMatched = 1;
            } else {
              this.crlfMatched = 0;
            }
          }
          break;
        }

        case WsParseState.Byte0: {
          const opcode = data[i++] & 0x0f;
          this.currentIsData = (opcode & 0x08) === 0;
          if (this.currentIsData) {
            activity = true;
          }
          this.state = WsParseState.Byte1;
          break;
        }

        case WsParseState.Byte1: {
          const b = data[i++];
          this.maskRem = (b & 0x80) !== 0 ? 4 : 0;
          const len7 = b & 0x7f;
          if (len7 < 126) {
            this.payloadRem = BigInt(len7);
            this.advanceAfterLength();
          } else if (len7 === 126) {
            this.extLenRem = 2;
            this.payloadRem = 0n;
            this.state = WsParseState.ExtLen;
          } else {
            this.extLenRem = 8;
            this.payloadRem = 0n;
            this.state = WsParseState.ExtLen;
          }
          break;
        }

        case WsParseState.ExtLen: {
          this.payloadRem = (this.payloadRem << 8n) | BigInt(data[i++]);
          this.extLenRem--;
          if (this.extLenRem === 0) {
            this.payloadRem &= (1n << 63n) - 1n;
            this.advanceAfterLength();
          }
          break;
        }

        case WsParseState.Mask: {
          const skip = Math.min(data.length - i, this.maskRem);
          i += skip;
          this.maskRem -= skip;
          if (this.maskRem === 0) {
            this.state = this.payloadRem > 0n ? WsParseState.Payload : WsParseState.Byte0;
          }
          break;
        }

        case WsParseState.Payload: {
          const avail = BigInt(data.length - i);
          const skip = avail > this.payloadRem ? this.payloadRem : avail;
          i += Number(skip);
          this.payloadRem -= skip;
          if (this.currentIsData && skip > 0n) {
            activity = true;
          }
          if (this.payloadRem === 0n) {
            this.state = WsParseState.Byte0;
          }
          break;
        }
      }
    }
    return activity;
  }

  private advanceAfterLength(): void {
    if (this.maskRem > 0) {
      this.state = WsParseState.Mask;
    } else if (this.payloadRem > 0n) {
      this.state = WsParseState.Payload;
    } else {
      this.state = WsParseState.Byte0;
    }
  }
}
