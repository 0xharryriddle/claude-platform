import { path } from './tree';
import type { Chat } from './types';

const ephemeral = { type: 'ephemeral' };

// buildRequest packs the branch ending at leafId (handbook §7.1): the system
// prompt and the second-to-last turn carry cache breakpoints so the next turn
// reuses the prefix. Empty assistant turns (failed or stopped before a token)
// are dropped and the user turns they separated are joined, so the request
// keeps alternating roles.
export function buildRequest(chat: Chat, leafId: string): object {
  const turns: { role: 'user' | 'assistant'; text: string }[] = [];
  for (const m of path(chat.history, leafId)) {
    if (m.role === 'assistant' && m.text.trim() === '') continue;
    const last = turns[turns.length - 1];
    if (last && last.role === m.role) last.text += '\n\n' + m.text;
    else turns.push({ role: m.role, text: m.text });
  }
  const messages = turns.map((t, i) => ({
    role: t.role,
    content: [i === turns.length - 2 ? { type: 'text', text: t.text, cache_control: ephemeral } : { type: 'text', text: t.text }],
  }));
  return {
    model: chat.model,
    max_tokens: chat.maxTokens || 1024,
    stream: true,
    ...(chat.system ? { system: [{ type: 'text', text: chat.system, cache_control: ephemeral }] } : {}),
    messages,
  };
}
