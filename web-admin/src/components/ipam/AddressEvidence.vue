<script setup lang="ts">
import { ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { addressHistory, type AddressEvidence } from '@/service/api/goddi/ipam';
import { ipamStatusLabel } from '@/composables/useIpamLifecycle';
import { formatAPITime, recentLogWindow, toLocalInput } from '@/utils/datetime';

const props = defineProps<{ spaceId: string; ip: string; dns: boolean; dhcp: boolean }>();
const { t } = useI18n();
const instant = ref(toLocalInput(new Date()));
const data = ref<AddressEvidence>();
const pending = ref(false);
const problem = ref('');
let request = 0;
const keys: Record<string, string> = { bind:'ddi.bind', renew:'ddi.renew', expire:'ddi.expire', decline:'ddi.decline', release:'ddi.release', discover_offer:'ddi.offer' };

function clear() {
  request++;
  problem.value = '';
  pending.value = false;
  data.value = undefined;
}

async function fetchHistory() {
  clear();
  const current = request;
  const date = new Date(instant.value);
  if (!Number.isFinite(date.getTime()) || date > new Date()) {
    problem.value = t('ddi.pastOnly');
    return;
  }
  pending.value = true;
  try {
    const result = await addressHistory(props.spaceId, props.ip, date.toISOString());
    if (request === current) data.value = result;
  } catch (err) {
    if (request === current) problem.value = err instanceof Error ? err.message : t('common.failed');
  } finally {
    if (request === current) pending.value = false;
  }
}

function logParams(kind: 'dhcp' | 'dns') {
  const window = recentLogWindow(data.value ? new Date(data.value.at) : new Date());
  return kind === 'dhcp' ? { ip: props.ip, ...window } : { client_ip: props.ip, ...window };
}
</script>

<template>
  <section class="evidence">
    <form v-if="dhcp" @submit.prevent="fetchHistory">
      <label for="address-instant">{{ t('ddi.historyPoint') }}</label>
      <input id="address-instant" v-model="instant" type="datetime-local" step="1" @input="clear" />
      <TButton type="submit" :loading="pending" variant="outline">{{ t('ddi.asOf') }}</TButton>
    </form>
    <TAlert v-if="problem" theme="error" :message="problem" />
    <template v-if="data">
      <p>{{ formatAPITime(data.at) }} · {{ t('ddi.factsHelp') }}</p>
      <h4>{{ t('ddi.planAt') }}</h4>
      <p v-if="data.plan">
        {{ formatAPITime(data.plan.at) }} · {{ ipamStatusLabel(t,data.plan.status) }}
        · {{ t('ipam.addresses.owner') }} {{ data.plan.owner || t('ddi.unknown') }} {{ data.plan.hostname }}
        · {{ t('ipam.detail.changedBy') }} {{ data.plan.changed_by || t('ddi.unknown') }}
      </p>
      <p v-else>{{ t('ddi.eventsUnknown') }}</p>
      <h4>{{ t('ddi.factsAt') }}</h4>
      <p v-if="!data.events.length">{{ t('ddi.eventsUnknown') }}</p>
      <ol v-else>
        <li v-for="(event,index) in data.events" :key="index">
          <strong>{{ t(keys[event.action] || 'ddi.unknown') }}</strong>
          · {{ event.hostname }} {{ event.mac }} · {{ formatAPITime(event.at) }}
          <div>{{ event.source }} · {{ t('logs.dhcp.scope') }} {{ event.scope_id }} · {{ event.lease_id }}</div>
        </li>
      </ol>
      <p v-if="data.truncated">{{ t('ddi.limitEvents') }}</p>
      <template v-if="data.publications">
        <h4>{{ t('ddi.pastDNS') }}</h4>
        <p v-if="!data.publications.length">{{ t('ddi.eventsUnknown') }}</p>
        <ol v-else>
          <li v-for="(change,index) in data.publications" :key="index">
            {{ t(change.action === 'add' ? 'ddi.recordAdd' : 'ddi.recordDelete') }}
            · {{ change.name }} {{ change.type }} {{ change.value }}
            <div>{{ formatAPITime(change.at) }} · {{ change.zone_id }}</div>
          </li>
        </ol>
      </template>
    </template>
    <nav v-if="dhcp || dns">
      <span>{{ t('ddi.candidateLogs') }} · {{ t('ddi.recent') }}</span>
      <RouterLink v-if="dns" :to="{ path:'/logs/dns', query:logParams('dns') }">DNS</RouterLink>
      <RouterLink v-if="dhcp" :to="{ path:'/logs/dhcp', query:logParams('dhcp') }">DHCP</RouterLink>
    </nav>
  </section>
</template>

<style scoped>
.evidence { margin: 16px 0; font-size: 13px; overflow-wrap: anywhere; }
form, nav { display: flex; align-items: center; flex-wrap: wrap; gap: 10px; margin: 12px 0; }
label, h4 { font-weight: 600; }
input { background: var(--td-bg-color-container); color: var(--td-text-color-primary); padding: 5px 10px; border: 1px solid var(--td-border-level-2-color); border-radius: var(--td-radius-default); max-width: 100%; }
ol { max-height: 220px; overflow: auto; padding-left: 22px; }
li { margin-bottom: 8px; }
li div, p, nav { color: var(--td-text-color-secondary); }
a { color: var(--td-brand-color); }
</style>
