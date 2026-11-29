<script lang="ts">
  import { tokensPerSecond, waterfall } from '../lib/inspect';
  import type { Meta } from '../lib/types';

  let { meta }: { meta: Meta } = $props();

  const m = $derived(meta.metrics);
  const bars = $derived(waterfall(m));
  const span = $derived(Math.max(1, ...bars.map((b) => b.end)));
  const tps = $derived(tokensPerSecond(meta));
  const route = $derived([
    ['target', meta.target],
    ['request-id', m.headers['request-id']],
    ['traceparent', m.headers['traceparent']],
    ['x-l7', m.headers['x-l7']],
    ['x-backend', m.headers['x-backend']],
  ]);
  const fmt = (ms: number) => (ms < 10 ? ms.toFixed(1) : Math.round(ms).toString()) + ' ms';
</script>

<div class="mt-2 space-y-3 rounded-lg border border-g10 bg-g3 p-3 text-xs" data-testid="inspector">
  <section>
    <h3 class="mb-1 font-semibold text-g60">Route</h3>
    <dl class="grid grid-cols-[8rem_1fr] gap-x-2 gap-y-0.5">
      {#each route as [k, v]}
        <dt class="text-g60">{k}</dt>
        <dd class="truncate font-mono">{v || '—'}</dd>
      {/each}
    </dl>
  </section>

  <section>
    <h3 class="mb-1 font-semibold text-g60">Timing <span class="font-normal">(BFF → upstream above, browser below)</span></h3>
    {#each bars as b}
      <div class="grid grid-cols-[7rem_1fr_4.5rem] items-center gap-2">
        <span class="text-g60">{b.side === 'bff' ? 'BFF ' : ''}{b.label}</span>
        <div class="relative h-2.5 rounded bg-g6">
          <div
            class="absolute h-full rounded {b.side === 'bff' ? 'bg-g40' : 'bg-accent'}"
            style="left: {(b.start / span) * 100}%; width: {Math.max(0.5, ((b.end - b.start) / span) * 100)}%"
          ></div>
        </div>
        <span class="text-right font-mono">{fmt(b.end - b.start)}</span>
      </div>
    {:else}
      <p class="text-g40">no timings</p>
    {/each}
  </section>

  <section>
    <h3 class="mb-1 font-semibold text-g60">Usage</h3>
    <p class="font-mono">
      in {meta.usage?.input_tokens ?? '—'} · out {meta.usage?.output_tokens ?? '—'} · cache read {meta.usage?.cache_read_input_tokens ?? '—'}
      · stop {meta.stopReason ?? '—'} · {tps === null ? '—' : tps.toFixed(1)} tok/s
    </p>
  </section>

  <section>
    <h3 class="mb-1 font-semibold text-g60">Status</h3>
    <p class="font-mono">
      {m.outcome ?? 'streaming'} · HTTP {m.status ?? '—'}{m.error ? ` · ${m.error.type}: ${m.error.message}` : ''}{m.headers['retry-after']
        ? ` · retry-after ${m.headers['retry-after']}s`
        : ''}
    </p>
  </section>

  <details>
    <summary class="cursor-pointer font-semibold text-g60">Raw events ({meta.events.length}{meta.events.length >= 500 ? ', capped' : ''})</summary>
    <pre class="mt-1 max-h-64 overflow-auto font-mono whitespace-pre">{meta.events.map((e) => JSON.stringify(e)).join('\n')}</pre>
  </details>
</div>
