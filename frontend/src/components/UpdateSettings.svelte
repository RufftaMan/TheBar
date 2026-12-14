<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '../lib/api';
  import { app } from '../lib/store.svelte';
  import type { UpdateMode } from '../lib/types';

  let { project, service, named }: { project: string; service: string; named: boolean } = $props();

  interface Prefs {
    mode: UpdateMode | '';
    labelMode: UpdateMode | '';
    effective: UpdateMode;
    before: string;
    after: string;
    blocked: string;
    noManual: boolean;
    enabled: boolean;
  }
  const names: Record<UpdateMode, string> = { off: 'Off', notify: 'Notify only', auto: 'Update automatically' };
  const url = $derived(`/api/autoupdate/${encodeURIComponent(project)}/${encodeURIComponent(service)}`);

  let prefs = $state<Prefs | null>(null);
  let before = $state('');
  let after = $state('');
  let busy = $state(false);
  const changed = $derived(!!prefs && (before !== prefs.before || after !== prefs.after));

  async function load() {
    prefs = await api.get<Prefs>(url);
  }
  onMount(async () => {
    try {
      await load();
      before = prefs!.before;
      after = prefs!.after;
    } catch (e) {
      app.toast((e as Error).message, 'error');
    }
  });

  /** Saves mode and commands together; what isn't being changed keeps its saved value. */
  async function save(next: { mode?: string; before?: string; after?: string }) {
    busy = true;
    try {
      await api.put(url, { mode: prefs!.mode, before: prefs!.before, after: prefs!.after, ...next });
      await load();
      if (next.before !== undefined) {
        before = prefs!.before;
        after = prefs!.after;
        app.toast(`Commands for ${service} saved`, 'ok');
      }
    } catch (e) {
      app.toast((e as Error).message, 'error');
    }
    busy = false;
  }
</script>

{#if prefs}
  <div class="svc">
    <div class="row">
      {#if named}<span class="name mono">{service}</span>{/if}
      <select aria-label="Updates for {service}" value={prefs.mode} disabled={busy} onchange={(e) => save({ mode: (e.currentTarget as HTMLSelectElement).value })}>
        <option value="">Default: {names[prefs.labelMode || 'notify']}{prefs.labelMode ? ' (compose label)' : ''}</option>
        <option value="off">{names.off}</option>
        <option value="notify">{names.notify}</option>
        <option value="auto">{names.auto}</option>
      </select>
    </div>
    {#if prefs.noManual}
      <span class="note warn">Can't update: {prefs.blocked}.</span>
    {:else if prefs.effective === 'auto' && prefs.blocked}
      <span class="note warn">Won't update automatically: {prefs.blocked}.</span>
    {:else if prefs.effective === 'auto' && !prefs.enabled}
      <span class="note warn">Automatic updates are switched off in Settings.</span>
    {/if}
    <details open={!!(prefs.before || prefs.after)}>
      <summary>Commands before and after updating</summary>
      <textarea rows="2" class="mono" bind:value={before} placeholder="before, e.g. a database dump" aria-label="Command before updating {service}"></textarea>
      <textarea rows="2" class="mono" bind:value={after} placeholder="after (UPDATE_OK is 1 or 0)" aria-label="Command after updating {service}"></textarea>
      <button class="btn sm" disabled={!changed || busy} onclick={() => save({ before, after })}>Save commands</button>
    </details>
  </div>
{/if}

<style>
  .svc {
    display: grid;
    gap: 5px;
  }
  .row {
    display: flex;
    gap: 10px;
    align-items: center;
  }
  .row select {
    flex: 1;
  }
  .name {
    font-size: 12px;
    min-width: 90px;
  }
  .note {
    font-size: 12px;
  }
  .warn {
    color: var(--warning, #e5b567);
  }
  details {
    font-size: 12px;
    color: var(--text-3);
  }
  summary {
    cursor: pointer;
  }
  textarea {
    display: block;
    width: 100%;
    margin: 6px 0;
    font-size: 12px;
    resize: vertical;
  }
</style>
