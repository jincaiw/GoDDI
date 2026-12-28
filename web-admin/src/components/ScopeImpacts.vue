<script setup lang="ts">
import { ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { formatAPITime } from '@/utils/datetime';
import { get } from '@/service/api/goddi/client';

interface Cut {
  id: string
  digest: string
  version: number
  report?: {
    at: string
    before: string
    after: string
    space_id:string
    blocked: boolean
    truncated: boolean
    active:number
    held:number
    quarantined:number
    offers:number
    reservations:number
    objects: Array<{ id:string; kind:string; reason:string; ip:string }>
  }
}
const { t } = useI18n();
const props = defineProps<{ scope: string }>();
const cuts = ref<Cut[]>([]);
const busy = ref(false);
const failed = ref(false);
const reasons:Record<string,string> = { in_pool:'ddi.inPool', removed:'ddi.removed', added:'ddi.added', disabled:'ddi.scopeDisabled',overlap:'ddi.overlap' };
const kinds:Record<string,string> = { active:'ddi.active', offered:'ddi.offered',conflict:'ipam.addresses.statusConflict',reservation:'ipam.addresses.statusReserved',hold:'ddi.hold' };
let sequence = 0;
async function load() {
  const current = ++sequence;
  busy.value = true;
  failed.value = false;
  cuts.value = [];
  try {
    const values = await get<Cut[]>('/ddi/draft-impact', { scope_id:props.scope });
    if (current === sequence) cuts.value = values;
  } catch {
    if (current === sequence) failed.value = true;
  } finally {
    if (current === sequence) busy.value = false;
  }
}
watch(() => props.scope, load, { immediate:true });
</script>

<template>
  <div class="drafts">
    <div class="intro">
      <span>{{ t('ddi.impactNow') }}</span>
      <TButton variant="text" :loading="busy" @click="load">{{ t('common.refresh') }}</TButton>
    </div>
    <TAlert v-if="failed" theme="error" :message="t('ddi.impactUnknown')" />
    <TEmpty v-else-if="!busy && !cuts.length" size="small" :description="t('ddi.noDraft')" />
    <article v-for="cut of cuts" :key="cut.id">
      <h4>{{ cut.id }} · v{{ cut.version }}</h4>
      <code>{{ cut.digest }}</code>
      <TAlert v-if="!cut.report" theme="warning" :message="t('ddi.impactUnknown')" />
      <template v-else>
        <p>{{ cut.report.before }} → {{ cut.report.after }}</p>
        <p>{{ t('ipam.detail.space') }} {{ cut.report.space_id }} · {{ formatAPITime(cut.report.at) }}</p>
        <TAlert :theme="cut.report.blocked ? 'warning' : 'success'" :message="t(cut.report.blocked ? 'ddi.impactStop' : 'ddi.impactClear')" />
        <p>{{ t('ddi.active') }} {{ cut.report.active }} · {{ t('ddi.offered') }} {{ cut.report.offers }} · {{ t('ddi.hold') }} {{ cut.report.held }} · {{ t('ipam.addresses.statusConflict') }} {{ cut.report.quarantined }} · {{ t('ipam.addresses.statusReserved') }} {{ cut.report.reservations }}</p>
        <p v-if="cut.report.truncated">{{ t('ddi.impactMax') }}</p>
        <ul>
          <li v-for="obj in cut.report.objects" :key="obj.kind+obj.id">
            <strong>{{ obj.ip }}</strong> · {{ t(kinds[obj.kind]) }} · {{ t(reasons[obj.reason]) }}
            <div>{{ obj.id }}</div>
          </li>
        </ul>
      </template>
    </article>
  </div>
</template>

<style scoped>
.drafts { overflow-wrap: anywhere; }
.intro { display:flex; align-items:center; justify-content:space-between; gap:16px; }
article { margin-top: 12px; border-top: 1px solid var(--td-component-border); }
.intro, code, li div { color: var(--td-text-color-secondary); font-size: 13px; }
ul { padding-inline-start: 16px; }
li { padding: 4px 0; }
</style>
