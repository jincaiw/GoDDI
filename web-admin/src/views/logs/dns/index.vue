<script setup lang="ts">
import { computed, h } from 'vue';
import { useI18n } from 'vue-i18n';
import { Tag as TTag } from 'tdesign-vue-next';
import type { PrimaryTableCol } from 'tdesign-vue-next';
import { formatAPITime } from '@/utils/datetime';
import LogTable from '@/components/LogTable.vue';
import type { DNSQueryLog } from '@/service/api/goddi/dns';

defineOptions({ name: 'DNSQueryLogsPage' });

const { t } = useI18n();

function yesNo(value: boolean) {
  return h(
    TTag,
    { size: 'small', theme: value ? 'success' : 'default', variant: 'light' },
    () => (value ? t('common.yes') : t('common.no'))
  );
}

const columns = computed<PrimaryTableCol[]>(() => [
  { colKey: 'query_name', title: t('logs.dns.queryName'), minWidth: 185, ellipsis: true },
  { colKey: 'query_type', title: t('logs.dns.queryType'), width: 96 },
  { colKey: 'client_ip', title: t('logs.dns.clientIp'), width: 148, ellipsis: true },
  { colKey: 'response_code', title: t('logs.dns.responseCode'), width: 118, cell: (_h, { row }) => (row as DNSQueryLog).response_code || '—' },
  {
    colKey: 'response_time_ms',
    title: t('logs.dns.responseTime'),
    width: 110,
    cell: (_h, { row }) => {
      const log = row as DNSQueryLog;
      return log.response_time_known === false || !Number.isFinite(log.response_time_ms) ? '—' : `${log.response_time_ms} ms`;
    }
  },
  { colKey: 'cached', title: t('logs.dns.cached'), width: 83, cell: (_h, { row }) => yesNo(Boolean((row as DNSQueryLog).cached)) },
  { colKey: 'blocked', title: t('logs.dns.blocked'), width: 83, cell: (_h, { row }) => yesNo(Boolean((row as DNSQueryLog).blocked)) },
  { colKey: 'upstream', title: t('logs.dns.upstream'), width: 142, ellipsis: true, cell: (_h, { row }) => (row as DNSQueryLog).upstream || '—' },
  { colKey: 'created_at', title: t('common.createdAt'), width: 220, cell: (_h, { row }) => formatAPITime((row as DNSQueryLog).created_at) }
]);
</script>

<template>
  <div class="td-page">
    <TCard :bordered="false" class="td-page-header">
      <div class="td-page-title">
        <h2>{{ t('logs.dns.title') }}</h2>
      </div>
    </TCard>
    <LogTable kind="dns" :columns="columns" />
  </div>
</template>

<style scoped>
.td-page {
  display: flex;
  flex-direction: column;
  gap: 16px;
}
.td-page-header :deep(.t-card__body) {
  padding: 16px 20px;
}
</style>