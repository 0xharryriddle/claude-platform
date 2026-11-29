import { describe, expect, it } from 'vitest';
import { blocks } from './markdown';

describe('blocks', () => {
  it('splits text and fenced code with lang', () => {
    expect(blocks('Before\n```go\nfmt.Println(1)\n```\nAfter')).toEqual([
      { kind: 'text', text: 'Before' },
      { kind: 'code', lang: 'go', text: 'fmt.Println(1)', open: false },
      { kind: 'text', text: 'After' },
    ]);
  });

  it('an unclosed fence is an open code block', () => {
    expect(blocks('Look:\n```\nline 1\nline')).toEqual([
      { kind: 'text', text: 'Look:' },
      { kind: 'code', lang: '', text: 'line 1\nline', open: true },
    ]);
  });

  it('text without fences is one block', () => {
    expect(blocks('one\n\ntwo')).toEqual([{ kind: 'text', text: 'one\n\ntwo' }]);
    expect(blocks('')).toEqual([]);
  });

  it('tildes and backticks inside text stay text', () => {
    expect(blocks('use `x` and ~~y~~ or ``` inline')).toEqual([{ kind: 'text', text: 'use `x` and ~~y~~ or ``` inline' }]);
  });

  it('a tilde fence closes only with tildes', () => {
    expect(blocks('~~~\na\n```\nb\n~~~')).toEqual([{ kind: 'code', lang: '', text: 'a\n```\nb', open: false }]);
  });
});
