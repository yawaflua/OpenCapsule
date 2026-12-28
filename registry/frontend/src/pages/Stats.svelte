<script lang="ts">
  import { onMount } from 'svelte'
  import StateView from '../lib/StateView.svelte'
  import { api, ApiError } from '../lib/api'
  import { link } from '../lib/router'
  import { locale, t } from '../lib/i18n'
  import type { TelemetryBucket, TelemetryStats, TelemetryWindowStats } from '../types'

  let stats: TelemetryStats | null = null
  let windowKey: 'last_7d' | 'last_30d' = 'last_30d'
  let loading = true
  let error = ''

  onMount(load)

  async function load() {
    loading = true
    error = ''
    try {
      stats = await api.telemetryStats()
    } catch (reason) {
      error = reason instanceof ApiError ? reason.message : $t('Статистика недоступна')
    } finally {
      loading = false
    }
  }

  $: current = stats ? (stats[windowKey] as TelemetryWindowStats) : null
  $: topSpeaker = current?.speaker_models?.[0]?.name ?? '—'
  $: topProvider = current?.providers?.[0]?.name ?? '—'

  function maxCount(items: TelemetryBucket[] | undefined): number {
    if (!items || items.length === 0) return 1
    return Math.max(1, ...items.map((item) => item.count))
  }

  function pct(count: number, total: number): string {
    if (!total) return ''
    return `${Math.round((count / total) * 100)}%`
  }

  function formatUpdated(iso: string | undefined): string {
    if (!iso) return ''
    try {
      return new Intl.DateTimeFormat($locale === 'en' ? 'en-US' : 'ru-RU', {
        dateStyle: 'medium',
        timeStyle: 'short',
      }).format(new Date(iso))
    } catch {
      return iso
    }
  }
</script>

<div class="page stats-page">
  <header class="stats-header">
    <div>
      <p class="overline">{$t('Открытая телеметрия')}</p>
      <h1>{$t('Статистика OpenCapsule')}</h1>
      <p class="muted">
        {$t('Анонимная агрегированная статистика активных установок: модели колонок, провайдеры ИИ, движки речи, версии и популярные плагины из каталога. Без личных данных, фраз и ошибок.')}
      </p>
    </div>
    <div class="stats-controls">
      <div class="segmented" role="group" aria-label={$t('Период статистики')}>
        <button type="button" class:active={windowKey === 'last_7d'} on:click={() => (windowKey = 'last_7d')}>
          {$t('7 дней')}
        </button>
        <button type="button" class:active={windowKey === 'last_30d'} on:click={() => (windowKey = 'last_30d')}>
          {$t('30 дней')}
        </button>
      </div>
      <button class="button tonal" type="button" on:click={load} disabled={loading}>
        {$t('Обновить')}
      </button>
    </div>
  </header>

  {#if loading}
    <StateView kind="loading" title={$t('Загрузка статистики')} message={$t('Собираем агрегированные данные.')}/>
  {:else if error}
    <StateView kind="error" title={$t('Статистика недоступна')} message={error}>
      <button class="button tonal" on:click={load}>{$t('Повторить')}</button>
    </StateView>
  {:else if !current || current.active_servers === 0}
    <StateView
      title={$t('Пока нет данных за выбранный период')}
      message={$t('Как только серверы отправят анонимные отчёты телеметрии, здесь появятся графики.')}
    />
  {:else}
    <section class="stats-kpi-grid" aria-label={$t('Сводка')}>
      <article class="stats-kpi">
        <span class="stats-kpi-label">{$t('Активных серверов')}</span>
        <strong>{current.active_servers}</strong>
      </article>
      <article class="stats-kpi">
        <span class="stats-kpi-label">{$t('Колонок')}</span>
        <strong>{current.total_speakers}</strong>
      </article>
      <article class="stats-kpi">
        <span class="stats-kpi-label">{$t('Популярная колонка')}</span>
        <strong class="stats-kpi-text">{topSpeaker}</strong>
      </article>
      <article class="stats-kpi">
        <span class="stats-kpi-label">{$t('Популярный провайдер')}</span>
        <strong class="stats-kpi-text">{topProvider}</strong>
      </article>
    </section>

    <section class="stats-grid">
      {#each [
        { title: 'Модели колонок', items: current.speaker_models, total: current.total_speakers, isPlugin: false },
        { title: 'Провайдеры ИИ', items: current.providers, total: current.active_servers, isPlugin: false },
        { title: 'Распознавание речи (STT)', items: current.stt_kinds, total: current.active_servers, isPlugin: false },
        { title: 'Синтез речи (TTS)', items: current.tts_kinds, total: current.active_servers, isPlugin: false },
        { title: 'Активация (KWS)', items: current.kws_modes, total: current.active_servers, isPlugin: false },
        { title: 'Популярные плагины из каталога', items: current.catalog_plugins, total: current.active_servers, isPlugin: true },
        { title: 'Платформы / SoC колонок', items: current.speaker_socs, total: current.total_speakers, isPlugin: false },
        { title: 'Версии сервера', items: current.server_versions, total: current.active_servers, isPlugin: false },
        { title: 'Версии агента', items: current.agent_versions, total: current.total_speakers, isPlugin: false },
        { title: 'ОС / архитектура сервера', items: current.server_os_arch, total: current.active_servers, isPlugin: false },
      ] as card (card.title)}
        <article class="stats-card">
          <h3>{$t(card.title)}</h3>
          {#if !card.items || card.items.length === 0}
            <p class="muted stats-empty">{$t('Нет данных')}</p>
          {:else}
            {@const top = maxCount(card.items)}
            <ul class="stats-bars">
              {#each card.items as item (item.name)}
                <li>
                  <div class="stats-bar-head">
                    {#if card.isPlugin}
                      <a class="stats-plugin-link" href={`/project/${encodeURIComponent(item.name)}`} use:link>{item.name}</a>
                    {:else}
                      <span>{item.name}</span>
                    {/if}
                    <span class="stats-bar-val">
                      {item.count}
                      {#if card.total > 0}
                        <small>({pct(item.count, card.total)})</small>
                      {/if}
                    </span>
                  </div>
                  <div class="stats-bar-track" aria-hidden="true">
                    <div class="stats-bar-fill" style={`width:${Math.max(4, Math.round((item.count / top) * 100))}%`}></div>
                  </div>
                </li>
              {/each}
            </ul>
          {/if}
        </article>
      {/each}
    </section>

    {#if stats?.generated_at}
      <p class="muted stats-footnote">
        {$t('Обновлено')}: {formatUpdated(stats.generated_at)}
      </p>
    {/if}
  {/if}
</div>
