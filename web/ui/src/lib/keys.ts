// Enter sends, Shift+Enter is a newline, and nothing is sent while an IME is
// composing (isComposing, or keyCode 229 on browsers that report it that way).
export function shouldSend(e: { key: string; shiftKey: boolean; isComposing: boolean; keyCode: number }, text: string): boolean {
  return e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229 && text.trim() !== '';
}
