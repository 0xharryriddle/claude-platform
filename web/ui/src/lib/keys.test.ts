import { describe, expect, it } from 'vitest';
import { shouldSend } from './keys';

const enter = { key: 'Enter', shiftKey: false, isComposing: false, keyCode: 13 };

describe('shouldSend', () => {
  it('shouldSend respects IME, Shift and empty input', () => {
    expect(shouldSend(enter, 'hi')).toBe(true);
    expect(shouldSend({ ...enter, shiftKey: true }, 'hi')).toBe(false);
    expect(shouldSend({ ...enter, isComposing: true }, 'hi')).toBe(false);
    expect(shouldSend({ ...enter, keyCode: 229 }, 'hi')).toBe(false);
    expect(shouldSend(enter, '  \n ')).toBe(false);
    expect(shouldSend({ ...enter, key: 'a', keyCode: 65 }, 'hi')).toBe(false);
  });
});
