<script lang="ts">
  import { shouldSend } from '../lib/keys';

  let { streaming, disabled, onSend, onStop }: { streaming: boolean; disabled: boolean; onSend: (t: string) => void; onStop: () => void } =
    $props();
  let text = $state('');
  let box: HTMLTextAreaElement;

  function grow() {
    box.style.height = 'auto';
    box.style.height = Math.min(box.scrollHeight, 240) + 'px';
  }
  function submit() {
    if (streaming || disabled || !text.trim()) return;
    onSend(text.trim());
    text = '';
    queueMicrotask(grow);
  }
</script>

<div class="border-t border-g10 p-3">
  <div class="mx-auto flex max-w-3xl items-end gap-2 rounded-xl border border-g20 bg-g3 p-2">
    <textarea
      bind:this={box}
      bind:value={text}
      oninput={grow}
      onkeydown={(e) => {
        if (shouldSend(e, text)) {
          e.preventDefault();
          submit();
        }
      }}
      rows="1"
      placeholder="Message… (Enter to send, Shift+Enter for a new line)"
      aria-label="Message"
      class="max-h-60 flex-1 resize-none bg-transparent px-2 py-1 outline-none"
    ></textarea>
    {#if streaming}
      <button class="rounded-lg bg-fg px-3 py-1.5 text-sm text-bg" onclick={onStop}>Stop</button>
    {:else}
      <button class="rounded-lg bg-accent px-3 py-1.5 text-sm text-bg disabled:opacity-40" disabled={disabled || !text.trim()} onclick={submit}>Send</button>
    {/if}
  </div>
</div>
