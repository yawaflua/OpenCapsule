<script lang="ts">
  import { onMount } from 'svelte'
  import { session } from '../lib/session'
  import { api, ApiError, fileToBase64 } from '../lib/api'
  import { parsePluginArchive, type ParsedPluginArchive } from '../lib/zip'
  import Icon from '../lib/Icon.svelte'
  import StateView from '../lib/StateView.svelte'
  import { link, navigate } from '../lib/router'
  import { formatBytes } from '../utils'
  import type { Project, ProjectVersion, VersionTag } from '../types'
  import { t } from '../lib/i18n'

  export let projectId: string

  let project: Project | null = null
  let latestVersion: ProjectVersion | null = null
  let loading = true
  let loadError = ''
  let pending = false
  let error = ''
  let version = ''
  let description = ''
  let tag: VersionTag = 'VERSION_TAG_RELEASE'
  const protocolVersion = '1'
  let archive: File | null = null
  let parsedArchive: ParsedPluginArchive | null = null

  onMount(async () => {
    try {
      project = await api.projectById(projectId)
      const list = await api.versions(project.id)
      latestVersion = list.versions?.[0] ?? null
    } catch (reason) {
      loadError = reason instanceof ApiError ? reason.message : $t('Проект не открылся')
    } finally {
      loading = false
    }
  })

  async function chooseFile(event: Event) {
    const input = event.currentTarget as HTMLInputElement
    const file = input.files?.[0] ?? null
    error = ''
    parsedArchive = null
    if (file && file.size > 64 * 1024 * 1024) {
      error = $t('Архив больше 64 МБ. Выберите файл меньшего размера.')
      archive = null
      input.value = ''
      return
    }
    archive = file
    if (!file) return

    try {
      const parsed = await parsePluginArchive(await file.arrayBuffer())
      parsedArchive = parsed
      if (parsed.version) {
        version = parsed.version
      }
      if (project && parsed.id && parsed.id !== project.slug) {
        error = $t('id в plugin.json («{id}») не совпадает со slug проекта («{slug}»).', {
          id: parsed.id,
          slug: project.slug,
        })
      }
    } catch (reason) {
      error = reason instanceof Error ? reason.message : $t('Не удалось прочитать plugin.json из архива.')
    }
  }

  async function publish() {
    if (!project || !archive) {
      error = $t('Выберите архив версии.')
      return
    }
    if (parsedArchive?.id && parsedArchive.id !== project.slug) {
      error = $t('id в plugin.json («{id}») не совпадает со slug проекта («{slug}»).', {
        id: parsedArchive.id,
        slug: project.slug,
      })
      return
    }
    error = ''
    pending = true
    try {
      const data = await fileToBase64(archive)
      const resolvedAuthors =
        parsedArchive?.authors.length
          ? parsedArchive.authors
          : latestVersion?.metadata.authors?.length
            ? latestVersion.metadata.authors
            : $session?.user.username
              ? [$session.user.username]
              : []
      const resolvedLicenses =
        parsedArchive?.licenses.length
          ? parsedArchive.licenses
          : latestVersion?.metadata.licenses ?? []
      const resolvedReadme = parsedArchive?.readme || latestVersion?.readme || ''
      const resolvedMetaDesc = parsedArchive?.description || project.description || description.trim()

      await api.uploadVersion(project.id, {
        version: version.trim(),
        description: description.trim(),
        changelog: '',
        readme: resolvedReadme,
        tag,
        metadata: {
          slug: parsedArchive?.id || project.slug,
          description: resolvedMetaDesc,
          licenses: resolvedLicenses,
          authors: resolvedAuthors,
          abi_version: protocolVersion,
          api_version: protocolVersion,
          environment: parsedArchive?.environment ?? 'PLUGIN_ENVIRONMENT_UNSPECIFIED',
        },
        archive: { content_type: archive.type || 'application/zip', data },
      })
      navigate(`/projects/${project.id}?tab=versions&released=1`)
    } catch (reason) {
      error = reason instanceof ApiError ? reason.message : $t('Не удалось загрузить версию')
    } finally {
      pending = false
    }
  }
</script>

<div class="page editor-page release-page">
  {#if loading}
    <StateView kind="loading" title="Готовим релиз" message="Проверяем проект и доступ к публикации."/>
  {:else if loadError || !project}
    <StateView kind="error" title="Релиз недоступен" message={loadError || 'Проект не найден'}/>
  {:else}
    <a class="back-link" href={`/projects/${project.id}?tab=versions`} use:link><Icon name="arrow-left" size={20}/> {project.name}</a>
    <header class="page-heading"><p class="overline">{$t('Новая версия')}</p><h1>{$t('Подготовьте релиз')}</h1><p>{$t('Версия, среда запуска и id подставляются автоматически из plugin.json. Авторы, лицензии и описание проекта редактируются в настройках проекта.')}</p></header>

    <form class="release-layout" on:submit|preventDefault={publish}>
      <div class="release-form">
        {#if error}<div class="inline-message error" role="alert"><Icon name="warning" size={20}/><span>{error}</span></div>{/if}

        <fieldset class="form-section">
          <legend>{$t('Архив и версия')}</legend>
          <p>{$t('ZIP до 64 МБ с plugin.json в корне или в единственной папке. id в plugin.json должен совпадать с URL проекта.')}</p>
          <label class="drop-zone" class:has-file={archive}>
            <input type="file" accept=".zip,application/zip" required on:change={chooseFile}/>
            <span class="drop-icon"><Icon name={archive ? 'check' : 'release'} size={26}/></span>
            {#if archive}<span><strong>{archive.name}</strong><small>{$t('{size} · нажмите, чтобы заменить', { size: formatBytes(archive.size) })}</small></span>{:else}<span><strong>{$t('Выберите архив версии')}</strong><small>{$t('ZIP с plugin.json, не более 64 МБ')}</small></span>{/if}
          </label>
          <div class="field-row">
            <label class="field"><span>{$t('Версия')}</span><input bind:value={version} required maxlength="64" placeholder="1.0.0"/><small>{$t(parsedArchive?.version ? 'Подставлено из plugin.json' : 'До 64 символов')}</small></label>
            <label class="field"><span>{$t('Канал')}</span><select bind:value={tag}><option value="VERSION_TAG_RELEASE">Release</option><option value="VERSION_TAG_BETA">Beta</option><option value="VERSION_TAG_ALPHA">Alpha</option></select></label>
          </div>
          <label class="field"><span>{$t('Краткое описание версии')}</span><textarea bind:value={description} rows="4" maxlength="4096" placeholder={$t('Главные изменения этого релиза')}></textarea><small>{description.length}/4096</small></label>
        </fieldset>

        <div class="form-actions"><a class="button text" href={`/projects/${project.id}?tab=versions`} use:link>{$t('Отмена')}</a><button class="button filled" type="submit" disabled={pending}>{$t(pending ? 'Загружаем архив…' : 'Создать версию')}{#if !pending}<Icon name="release" size={20}/>{/if}</button></div>
      </div>

      <aside class="release-summary">
        <p class="overline">{$t('Перед публикацией')}</p>
        <h2>{version || $t('Новая версия')}</h2>
        <dl>
          <div><dt>{$t('Проект')}</dt><dd>{project.name}</dd></div>
          <div><dt>{$t('Канал')}</dt><dd>{tag.replace('VERSION_TAG_', '').toLowerCase()}</dd></div>
          <div><dt>{$t('Среда')}</dt><dd>{$t(parsedArchive?.environment === 'PLUGIN_ENVIRONMENT_BOTH' ? 'Колонка и сервер' : parsedArchive?.environment === 'PLUGIN_ENVIRONMENT_SERVER' ? 'Сервер' : parsedArchive?.environment === 'PLUGIN_ENVIRONMENT_AGENT' ? 'Колонка' : 'Из plugin.json')}</dd></div>
          <div><dt>{$t('Архив')}</dt><dd>{archive ? formatBytes(archive.size) : $t('Не выбран')}</dd></div>
        </dl>
        <div class="support-note"><Icon name="warning" size={21}/><p>{$t('После загрузки содержимое архива изменить нельзя. Авторов и лицензии можно поменять в настройках проекта.')}</p></div>
      </aside>
    </form>
  {/if}
</div>
