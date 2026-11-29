import type { StreamEvent } from './types';

// Incremental SSE parser (handbook §7.2): bytes arrive in arbitrary chunks that
// may cut a line or a UTF-8 character, so text is decoded in streaming mode and
// only complete lines are interpreted.
export function createParser(onEvent: (e: StreamEvent) => void) {
  const decoder = new TextDecoder();
  let buf = '';
  let type = '';
  let data: string[] = [];

  const dispatch = () => {
    if (data.length) onEvent({ type: type || 'message', data: data.join('\n') });
    type = '';
    data = [];
  };

  const line = (l: string) => {
    if (l === '') return dispatch();
    if (l.startsWith(':')) return;
    const i = l.indexOf(':');
    const field = i < 0 ? l : l.slice(0, i);
    let value = i < 0 ? '' : l.slice(i + 1);
    if (value.startsWith(' ')) value = value.slice(1);
    if (field === 'event') type = value;
    else if (field === 'data') data.push(value);
  };

  const drain = () => {
    let i: number;
    while ((i = buf.indexOf('\n')) >= 0) {
      line(buf.slice(0, i).replace(/\r$/, ''));
      buf = buf.slice(i + 1);
    }
  };

  return {
    feed(chunk: Uint8Array) {
      buf += decoder.decode(chunk, { stream: true });
      drain();
    },
    end() {
      buf += decoder.decode();
      drain();
      if (buf) line(buf.replace(/\r$/, ''));
      buf = '';
      dispatch();
    },
  };
}
