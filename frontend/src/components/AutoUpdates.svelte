<script lang="ts">
  import { onMount } from 'svelte';
  import Toggle from './Toggle.svelte';
  import { api } from '../lib/api';
  import { app } from '../lib/store.svelte';
  import { timeAgo } from '../lib/format';
  import type { UpdateRecord } from '../lib/types';

  interface State {
    enabled: boolean;
    from: string;
    to: string;
    waitDays: number;
    now: string; // TheBar's time of day, which the window refers to
    history: UpdateRecord[];
  }
  let s = $state<State | null>(null);

  async function load() {
    try {
      s = await api.get<State>('/api/autoupdate');
    } catch (e) {
      app.toast((e as Error).message, 'error');
    }
  }
  onMount(load);

  async function save(patch: Partial<State>) {
    const { enabled, from, to, waitDays } = { ...s!, ...patch };
    try {
      await api.put('/api/autoupdate', { enabled, from, to, waitDays });
    } catch (e) {
      app.toast((e as Error).message, 'error');
    }
    await load(); // shows what is really saved
  }
  const value = (e: Event) => (e.currentTarget as HTMLInputElement).value;
  const images = (r: UpdateRecord) => (r.from && r.to && r.from !== r.to ? `${r.from} → ${r.to}` : '');
</script>

{#if s}
  <label class="switchrow">
    <span class="txt">
      <span class="lbl">Automatic updates</span>
      <span class="hint">
        Only for services set to “Update automatically” on their card, or with <code>thebar.update=auto</code> in the compose file. New code from registries then runs without
        anyone looking at it.
      </span>
    </span>
    <Toggle checked={s.enabled} onchange={(v) => save({ enabled: v })} />
  </label>

  <div class="field">
    <div class="row">
      <label>Between <input type="time" value={s.from} onchange={(e) => save({ from: value(e) })} /></label>
      <label>and <input type="time" value={s.to} onchange={(e) => save({ to: value(e) })} /></label>
      <label>wait <input class="days" type="number" min="0" max="90" value={s.waitDays} onchange={(e) => save({ waitDays: Math.round(Number(value(e))) })} /> days</label>
    </div>
    <span class="hint">TheBar's time (now {s.now}). A new image must have been the newest for that many days; a newer one starts the wait again.</span>
  </div>

  <div class="field">
    <span class="lbl">Update history</span>
    {#if s.history.length}
      <ul>
        {#each s.history as r (r.id)}
          <li>
            <span class="what"><b>{r.project} / {r.service}</b> <span class="res {r.result}">{r.result}</span></span>
            <span class="hint">{timeAgo(r.time, app.now)} · {r.trigger === 'auto' ? 'automatic' : 'by hand'}{images(r) ? ` · ${images(r)}` : ''}</span>
            {#if r.message}<span class="hint">{r.message}</span>{/if}
          </li>
        {/each}
      </ul>
    {:else}
      <span class="hint">Nothing has been updated yet.</span>
    {/if}
  </div>
{/if}

<style>
  .field {
    display: grid;
    gap: 5px;
  }
  .switchrow {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 16px;
    cursor: pointer;
  }
  .txt {
    display: grid;
    gap: 2px;
  }
  .lbl {
    font-size: 12px;
    font-weight: 600;
    color: var(--text-2);
  }
  .hint {
    font-size: 12px;
    color: var(--text-3);
  }
  code {
    font-family: var(--mono);
    font-size: 11.5px;
    background: var(--surface-2);
    padding: 1px 4px;
    border-radius: 4px;
  }
  .row {
    display: flex;
    gap: 12px;
    align-items: center;
    flex-wrap: wrap;
    font-size: 12.5px;
  }
  .days {
    width: 64px;
  }
  ul {
    list-style: none;
    margin: 0;
    padding: 0;
    max-height: 220px;
    overflow: auto;
    display: grid;
    gap: 8px;
  }
  li {
    display: grid;
    gap: 1px;
    font-size: 12.5px;
  }
  .res {
    font-size: 11.5px;
    color: var(--text-3);
  }
  .res.ok {
    color: #7fce8f;
  }
  .res.failed,
  .res.interrupted {
    color: #f19a9a;
  }
  .res.cancelled {
    color: #e5b567;
  }
</style>
