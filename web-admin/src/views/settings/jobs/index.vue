<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { MessagePlugin, Tag as TTag } from 'tdesign-vue-next';
import type { PrimaryTableCol } from 'tdesign-vue-next';
import { formatAPITime } from '@/utils/datetime';
import { listJobs, type JobRecord } from '@/service/api/goddi/settings';

defineOptions({ name: 'SystemJobsPage' });

/**
 * Job centre (UI45): every asynchronous command the control plane accepted,
 * with its lifecycle status, its commit state and the reason when it failed.
 * The page reports what the server recorded; it never infers that a job
 * finished, and a job with commitState unknown is shown as not yet applied.
 */

const { t } = useI18n();

const jobs = ref<JobRecord[]>([]);
const loading = ref(false);
const error = ref('');
const page = ref(1);
const pageSize = 20;
const nextCursor = ref<string | null>(null);

function statusTheme(status: string): 'success' | 'warning' | 'danger' | 'default' {
  if (status === 'succeeded') return 'success';
  if (status === 'reconciling' || status === 'running') return 'warning';
  if (status === 'failed') return 'danger';
  return 'default';
}

function commitTheme(state: string): 'success' | 'warning' | 'danger' | 'default' {
  if (state === 'committed') return 'success';
  if (state === 'staged') return 'warning';
  if (state === 'aborted') return 'danger';
  return 'default';
}

// An unknown enum value must fall back to the raw value, never a raw i18n key.
function statusLabel(status: string): string {
  const key = `settings.jobs.statusValues.${status}`;
  const localized = t(key);
  return localized === key ? status : localized;
}

function commitLabel(state: string): string {
  const key = `settings.jobs.commitValues.${state}`;
  const localized = t(key);
  return localized === key ? state : localized;
}

// A failed job carries its reason in `problem`; showing the summary is what
// lets an operator act without reading the raw payload.
function problemText(job: JobRecord): string {
  if (!job.problem) return '-';
  const p = job.problem as Record<string, unknown>;
  const detail = p.detail ?? p.title ?? p.code;
  return typeof detail === 'string' && detail ? detail : JSON.stringify(job.problem);
}

const columns = computed<PrimaryTableCol[]>(() => [
  { colKey: 'id', title: t('settings.jobs.jobId'), width: 260, ellipsis: true },
  {
    colKey: 'status',
    title: t('settings.jobs.status'),
    width: 130,
    cell: (_h, { row }) => {
      const r = row as JobRecord;
      return _h(TTag, { theme: statusTheme(r.status), variant: 'light', size: 'small' }, () => statusLabel(r.status));
    }
  },
  {
    colKey: 'commitState',
    title: t('settings.jobs.commitState'),
    width: 130,
    cell: (_h, { row }) => {
      const r = row as JobRecord;
      return _h(TTag, { theme: commitTheme(r.commitState), variant: 'light', size: 'small' }, () => commitLabel(r.commitState));
    }
  },
  { colKey: 'requestId', title: t('settings.jobs.requestId'), width: 200, ellipsis: true },
  { colKey: 'createdAt', title: t('common.createdAt'), width: 200, cell: (_h, { row }) => formatAPITime((row as JobRecord).createdAt) },
  { colKey: 'updatedAt', title: t('settings.jobs.updatedAt'), width: 200, cell: (_h, { row }) => formatAPITime((row as JobRecord).updatedAt) },
  { colKey: 'problem', title: t('settings.jobs.problem'), ellipsis: true, cell: (_h, { row }) => problemText(row as JobRecord) }
]);

async function load() {
  loading.value = true;
  error.value = '';
  try {
    const result = await listJobs(page.value, pageSize);
    jobs.value = result.items ?? [];
    nextCursor.value = result.nextCursor ?? null;
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('common.failed');
    void MessagePlugin.error(error.value);
  } finally {
    loading.value = false;
  }
}

function nextPage() {
  if (!nextCursor.value) return;
  page.value += 1;
  void load();
}

function prevPage() {
  if (page.value <= 1) return;
  page.value -= 1;
  void load();
}

onMounted(load);
</script>

<template>
  <div class="td-page">
    <TCard :bordered="false" class="td-page-header">
      <div class="td-page-title">
        <h2>{{ t('settings.jobs.title') }}</h2>
        <p class="td-page-desc">{{ t('settings.jobs.description') }}</p>
      </div>
      <TButton variant="outline" :loading="loading" @click="load">{{ t('common.refresh') }}</TButton>
    </TCard>

    <TAlert v-if="error" theme="error" :message="error" class="td-page-alert" />

    <TCard :bordered="false">
      <TTable :columns="columns" :data="jobs" :loading="loading" row-key="id" size="small" stripe hover>
        <template #empty>
          <TEmpty :description="t('settings.jobs.empty')" />
        </template>
      </TTable>
      <div class="pager">
        <TButton variant="outline" size="small" :disabled="page <= 1" @click="prevPage">
          {{ t('settings.jobs.previous') }}
        </TButton>
        <span class="pager-info">{{ t('settings.jobs.page') }} {{ page }}</span>
        <TButton variant="outline" size="small" :disabled="!nextCursor" @click="nextPage">
          {{ t('settings.jobs.next') }}
        </TButton>
      </div>
    </TCard>
  </div>
</template>

<style scoped>
.td-page { display: flex; flex-direction: column; gap: 16px; }
.td-page-header :deep(.t-card__body) {
  display: flex; align-items: center; justify-content: space-between; gap: 16px; padding: 16px 20px;
}
.td-page-desc { margin: 4px 0 0; color: var(--td-text-color-secondary); font-size: 13px; }
.pager { display: flex; align-items: center; gap: 12px; margin-top: 12px; }
.pager-info { font-size: 13px; color: var(--td-text-color-secondary); }
</style>
