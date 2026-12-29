<script setup lang="ts">
import ToolDrawer from '@/components/ToolDrawer.vue';
import { ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { get } from '@/service/api/goddi/client';
import { formatAPITime } from '@/utils/datetime';

interface Incident {
  id:string; name:string; scope_id:string; stale:boolean; fired:string; recovered?:string; at_start:number; at_end?:number
}
interface Report {
  limits?: { free:number; seconds:number }
  observed?:string
  stale:boolean
  incidents: Incident[]
}

const {t}=useI18n();
const visible=defineModel<boolean>('visible',{required:true});
const report=ref<Report>();
const loading=ref(false);
const error=ref(false);
let seq=0;
async function load(){
  const current=++seq;
  loading.value=true;
  error.value=false;
  try{
    const result=await get<Report>('/dhcp/pool-incidents');
    if(current===seq)report.value=result;
  }catch{
    if(current===seq){error.value=true;report.value=undefined;}
  }finally{if(current===seq)loading.value=false;}
}
watch(visible,value=>{if(value)void load();});
</script>

<template>
  <ToolDrawer v-model:visible="visible" :header="t('ddi.poolAlerts')" size="min(620px,100vw)">
    <TButton :loading="loading" variant="outline" @click="load">{{ t('common.refresh') }}</TButton>
    <TAlert v-if="error" theme="error" :message="t('common.failed')" />
    <template v-if="report">
      <TAlert v-if="!report.limits" theme="info" :message="t('ddi.notMonitoring')" />
      <template v-else>
        <h4>{{ t('ddi.incidentThreshold',report.limits) }}</h4>
        <p>{{ t('ddi.observed') }} · {{ formatAPITime(report.observed) }}</p>
        <TAlert v-if="report.stale" theme="warning" :message="t('ddi.sampleStale')" />
        <p>{{ t('ddi.alertWindow') }}</p>
        <TEmpty v-if="!report.incidents.length&&!report.stale" :description="t('ddi.noIncident')" />
        <article v-for="item in report.incidents" :key="item.id">
          <h4>{{ item.name }} · {{ item.scope_id }}</h4>
          <p>{{ t('ddi.triggered') }} {{ formatAPITime(item.fired) }} · {{ t('ddi.available') }} {{ item.at_start }}</p>
          <p v-if="item.recovered">{{ t('ddi.recovered') }} {{ formatAPITime(item.recovered) }} · {{ t('ddi.available') }} {{ item.at_end }}</p>
          <TTag v-else theme="warning">{{ t(item.stale?'ddi.sampleStale':'ddi.ongoing') }}</TTag>
          <RouterLink :to="{path:'/logs/dhcp',query:{scope_id:item.scope_id}}">{{ t('logs.dhcp.title') }}</RouterLink>
        </article>
        <p>{{ t('ddi.deliveryState') }} · {{ t('ddi.deliveryUnavailable') }}</p>
      </template>
    </template>
  </ToolDrawer>
</template>

<style scoped>
article { border-block-start: 1px solid var(--td-component-border);padding-bottom:10px;overflow-wrap:anywhere; }
p { color:var(--td-text-color-secondary); }
a { color:var(--td-brand-color);margin-inline-start:12px; }
:deep(.t-alert) { margin-top:12px; }
</style>
