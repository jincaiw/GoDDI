<script setup lang="ts">
import { ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { MessagePlugin, Tag as TTag } from 'tdesign-vue-next';
import { usePermission } from '@/composables/usePermission';
import { formatAPITime } from '@/utils/datetime';
import { postSystemDiagnostics, type DiagnosticsJob } from '@/service/api/goddi/settings';

defineOptions({ name: 'SystemDiagnosticsPage' });

/**
 * Diagnostics pack page (UI44). The page asks the server to run its local
 * diagnostics and shows the job the server produced. It never fabricates a
 * result: before the first run there is nothing to display except the prompt,
 * and a failed run shows the server's reason.
 */

const { t } = useI18n();
const perm = usePermission();

const job = ref<DiagnosticsJob | null>(null);
const loading = ref(false);
const error = ref('');

function commitStateTheme(state: string | undefined): 'success' | 'warning' | 'danger' | 'default' {
  if (state === 'committed') return 'success';
  if (state === 'staged') return 'warning';
  if (state === 'aborted') return 'danger';
  return 'default';
}

async function run() {
  if (!perm.canWrite('settings')) return;
  loading.value = true;
  error.value = '';
  try {
    job.value = await postSystemDiagnostics();
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('common.failed');
    void MessagePlugin.error(error.value);
  } finally {
    loading.value = false;
  }
}
</script>

<template>
  <div class="td-page">
    <TCard :bordered="false" class="td-page-header">
      <div class="td-page-title">
        <h2>{{ t('settings.diagnostics.title') }}</h2>
        <p class="td-page-desc">{{ t('settings.diagnostics.description') }}</p>
      </div>
      <TButton v-if="perm.canWrite('settings')" theme="primary" :loading="loading" @click="run">
        {{ t('settings.diagnostics.run') }}
      </TButton>
    </TCard>

    <TAlert v-if="error" theme="error" :message="error" class="td-page-alert" />

    <TCard v-if="job" :bordered="false">
      <TDescriptions :column="2" bordered size="small">
        <TDescriptionsItem :label="t('settings.diagnostics.jobId')">{{ job.id }}</TDescriptionsItem>
        <TDescriptionsItem :label="t('settings.diagnostics.status')">
          <TTag :theme="commitStateTheme(job.commitState)" variant="light">{{ job.commitState || '-' }}</TTag>
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('common.createdAt')">{{ formatAPITime(job.createdAt) }}</TDescriptionsItem>
        <TDescriptionsItem :label="t('settings.diagnostics.updatedAt')">{{ formatAPITime(job.updatedAt) }}</TDescriptionsItem>
      </TDescriptions>
      <div class="summary">
        <div class="summary-label">{{ t('settings.diagnostics.summary') }}</div>
        <div class="summary-text">{{ job.result?.summary || t('settings.diagnostics.noSummary') }}</div>
      </div>
    </TCard>
    <TCard v-else-if="!loading" :bordered="false">
      <TEmpty :description="t('settings.diagnostics.notRun')" />
    </TCard>
  </div>
</template>

<style scoped>
.td-page { display: flex; flex-direction: column; gap: 16px; }
.td-page-header :deep(.t-card__body) {
  display: flex; align-items: center; justify-content: space-between; gap: 16px; padding: 16px 20px;
}
.td-page-desc { margin: 4px 0 0; color: var(--td-text-color-secondary); font-size: 13px; }
.summary { margin-top: 12px; }
.summary-label { font-size: 13px; color: var(--td-text-color-secondary); margin-bottom: 4px; }
.summary-text { font-size: 13px; word-break: break-word; }
</style>
