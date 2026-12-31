<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { useI18n } from 'vue-i18n';
import type { PrimaryTableCol } from 'tdesign-vue-next';
import RemoteTable from '@/components/RemoteTable.vue';
import { logTime, recentLogWindow, toLocalInput } from '@/utils/datetime';
import { listDNSQueryLogs } from '@/service/api/goddi/dns';
import { listDHCPLogs } from '@/service/api/goddi/dhcp';

const props = defineProps<{ kind: 'dns' | 'dhcp'; columns: PrimaryTableCol[] }>();
const { t } = useI18n();
const route = useRoute();
const router = useRouter();
const dns = computed(() => props.kind === 'dns');
const fields = computed(() => dns.value
  ? [['domain', t('logs.dns.queryName')], ['client_ip', t('logs.dns.clientIp')], ['query_type', t('logs.dns.queryType')], ['response_code', t('logs.dns.responseCode')]]
  : [['ip', t('logs.dhcp.clientIp')], ['mac', t('logs.dhcp.clientMac')], ['event_type', t('logs.dhcp.eventType')], ['scope_id', t('logs.dhcp.scope') + ' ID']]);
const params = computed(() => {
  const keys = [...fields.value.map(field => field[0]), 'start_time', 'end_time'];
  if (dns.value) keys.push('blocked');
  const entries: Record<string, string> = {};
  for (const key of keys) {
    const value = route.query[key];
    if (typeof value === 'string' && value.trim()) entries[key] = value.trim();
  }
  return entries;
});
const form = ref<Record<string, string>>({});
const times = ['start_time', 'end_time'];
const invalid = ref(false);
const collection = ref('');
let version = 0;
function isTimestamp(value: string) {
  return /^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d$/.test(value) && Number.isFinite(Date.parse(value.replace(' ', 'T') + 'Z'));
}

watch(params, next => {
  invalid.value = false;
  const values = { ...next };
  for (const key of times) {
    if (!values[key]) continue;
    if (isTimestamp(values[key])) values[key] = toLocalInput(new Date(values[key].replace(' ', 'T') + 'Z'));
    else invalid.value = true;
  }
  if (next.start_time && next.end_time && next.start_time > next.end_time) invalid.value = true;
  form.value = values;
}, { immediate: true });

function apply(extra: Record<string, string> = {}) {
  const query: Record<string, string> = {};
  for (const [key, value] of Object.entries(form.value)) {
    if (!value?.trim() || key in extra) continue;
    if (times.includes(key)) {
      const date = new Date(value);
      if (!Number.isFinite(date.getTime())) {
        invalid.value = true;
        return;
      }
      query[key] = logTime(date);
    } else if (key === 'event_type' || key === 'mac') query[key] = value.trim().toLowerCase();
    else if (key === 'response_code' || key === 'query_type') query[key] = value.trim().toUpperCase();
    else query[key] = value.trim();
  }
  Object.assign(query, extra);
  invalid.value = Boolean(query.start_time && query.end_time && query.start_time > query.end_time);
  if (!invalid.value) void router.push({ path: route.path, query });
}

async function fetcher(query: Record<string, unknown>) {
  const seq = ++version;
  const result = await (dns.value ? listDNSQueryLogs(query) : listDHCPLogs(query));
  if (seq === version) collection.value = result.collection ?? 'unknown';
  return result;
}
</script>

<template>
  <TCard :bordered="false" class="filters">
    <form @submit.prevent="apply()">
      <div class="fields">
        <label v-for="[key, label] of fields" :key="key">
          {{ label }}
          <TInput v-model="form[key]" :placeholder="label" clearable :maxlength="255" />
        </label>
        <label v-for="key of times" :key="key">
          {{ key === 'start_time' ? t('ddi.timeStart') : t('ddi.timeEnd') }}
          <input v-model="form[key]" type="datetime-local" step="1" />
        </label>
      </div>
      <div class="actions">
        <TButton type="submit">{{ t('common.search') }}</TButton>
        <TButton variant="outline" @click="apply(recentLogWindow())">{{ t('ddi.recent') }}</TButton>
        <template v-if="dns">
          <TButton variant="outline" @click="apply({ response_code: 'SERVFAIL' })">SERVFAIL</TButton>
          <TCheckbox :checked="form.blocked === 'true'" @change="(checked: boolean) => {form.blocked = checked ? 'true' : ''; apply()}">
            {{ t('logs.dns.blocked') }}
          </TCheckbox>
        </template>
        <TButton v-else variant="outline" @click="apply({ event_type: 'nak' })">{{ t('ddi.declined') }}</TButton>
        <TButton variant="text" @click="form = {}; apply()">{{ t('common.reset') }}</TButton>
        <span>{{ t('ddi.localLogs') }} · {{ Intl.DateTimeFormat().resolvedOptions().timeZone }}</span>
      </div>
    </form>
    <TAlert v-if="invalid" theme="warning" :message="t('ddi.badTime')" />
    <TAlert v-if="collection && collection !== 'true'" theme="info" :message="t(collection === 'false' ? 'ddi.logsOff' : 'ddi.logsUnknown')" />
  </TCard>
  <RemoteTable v-if="!invalid" :columns="columns" :fetcher="fetcher" :params="params" :empty-text="t('ddi.noLogs')" />
</template>

<style scoped>
form { container-type: inline-size; }
.fields {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 12px 16px;
}
@container (min-width: 490px) {
  .fields { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@container (min-width: 740px) {
  .fields { grid-template-columns: repeat(3, minmax(0, 1fr)); }
}
@container (min-width: 1180px) {
  .fields { grid-template-columns: repeat(4, minmax(0, 1fr)) repeat(2, minmax(230px, 1.3fr)); }
}
.fields > label, .actions > span {
  color: var(--td-text-color-secondary);
  font-size: 13px;
}
.fields > label { display: grid; min-width: 0; gap: 4px; }
.fields input[type="datetime-local"] {
  min-width: 0;
  box-sizing: border-box;
  height: 32px;
  border: 1px solid var(--td-border-level-2-color);
  border-radius: var(--td-radius-default);
  background: var(--td-bg-color-container);
  color: var(--td-text-color-primary);
  padding: 0 8px;
}
.actions { display: flex; flex-wrap: wrap; align-items: center; gap: 10px; margin-top: 14px; }
.actions > span { margin-inline-start: auto; }
.filters :deep(.t-alert) { margin-top: 12px; }
</style>
