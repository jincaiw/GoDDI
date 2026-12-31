<script setup lang="ts">
import ToolDrawer from '@/components/ToolDrawer.vue';
import { onMounted, ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { usePermission } from '@/composables/usePermission';
import {
  hostReadiness, inspectBackup, rehearseBackup, type Backup, type BackupCoverage, type HostCheck
} from '@/service/api/goddi/backup';
import { formatAPITime } from '@/utils/datetime';

const selection = defineModel<Backup | null>('backup',{required:true});
const {t,te} = useI18n();
const perm = usePermission();
const coverage = ref<BackupCoverage>();
const loading = ref(false);
const running = ref(false);
const failed = ref(false);
const operations = ref<HostCheck[]>();
const refreshing = ref(false);
const guidance = {
  pair:'hostPairHelp', takeover:'hostFenceHelp', recovery:'hostFenceHelp',
  restore:'hostRestoreHelp', upgrade:'hostUpgradeHelp', notification:'hostNotificationHelp'
};

function label(name: string){
  const key='ddi.backup_'+name;
  return te(key)?t(key):t('ddi.unknown');
}

let generation=0;
async function load(){
  const current=++generation;
  const row=selection.value;
  failed.value=false;
  coverage.value=undefined;
  if(!row)return;
  loading.value=true;
  try{
    const data=await inspectBackup(row.id);
    if(current===generation)coverage.value=data;
  } catch {
    if(current===generation)failed.value=true;
  } finally {
    if(current===generation)loading.value=false;
  }
}

async function rehearse(){
  const report=coverage.value;
  const row=selection.value;
  if(!row||!report?.digest||report.checksum==='mismatch'||running.value||!perm.canWrite('backup'))return;
  const current=generation;
  running.value=true;
  try{
    const receipt=await rehearseBackup(row.id,report.digest);
    if(current===generation)report.last=receipt;
  }catch{
    if(current===generation){
      failed.value=true;
      coverage.value=undefined;
    }
  }finally{running.value=false}
}

async function refresh(){
  if(!perm.canRead('settings')||!perm.canRead('backup')||refreshing.value)return;
  refreshing.value=true;
  try{operations.value=await hostReadiness()}catch{operations.value=undefined}
  finally{refreshing.value=false}
}
watch(selection,load);
onMounted(refresh);
</script>

<template>
  <TCard v-if="perm.canRead('settings') && perm.canRead('backup')" :title="t('ddi.hostReadiness')" :bordered="false">
    <template #actions><TButton variant="text" size="small" :loading="refreshing" @click="refresh">{{ t('common.refresh') }}</TButton></template>
    <p class="hint">{{ t('ddi.hostReadinessHint') }}</p>
    <div v-if="operations" class="checks">
      <article v-for="item of operations" :key="item.operation">
        <strong>{{ t(`ddi.host_${item.operation}`) }}</strong>
        <span>{{ item.missing.length ? t('ddi.hostMissing')+' · '+item.missing.map(k=>t(`ddi.host_${k}`)).join(' · ') : t('ddi.hostCheck') }}</span>
        <span class="hint">{{ t(`ddi.${guidance[item.operation]}`) }}</span>
        <span v-if="!item.last" class="hint">{{ t('ddi.hostNone') }}</span>
        <div v-else>
          <span>{{ t('ddi.hostLast') }} · {{ t(`ddi.host_${item.last.stage}`) }} · {{ formatAPITime(item.last.at) }}</span>
          <div>{{ t(`ddi.host_${item.last.status}`) }} <span v-if="item.last.http">(HTTP {{ item.last.http }})</span></div>
          <code>{{ t('ddi.hostReference') }} {{ item.last.reference }}</code>
          <div v-if="item.last.job"><code>{{ item.last.job }}</code></div>
        </div>
      </article>
    </div>
    <span v-else>{{ refreshing?t('common.loading'):t('ddi.unknown') }}</span>
  </TCard>

  <ToolDrawer :visible="!!selection" size="min(540px,100vw)" :header="t('ddi.backupScope')" @close="selection=null">
    <p v-if="selection">{{ selection.description || selection.id }}</p>
    <p class="hint">{{ t('ddi.backupScopeHint') }}</p>
    <div v-if="loading">{{ t('common.loading') }}</div>
    <div v-if="failed" role="alert">{{ t('common.failed') }} <TButton variant="text" @click="load">{{ t('common.retry') }}</TButton></div>
    <section v-if="coverage" class="details">
      <div>
        <strong>{{ t('ddi.backupProof') }}</strong>
        <TTag variant="light" :theme="coverage.checksum==='verified'?'success':coverage.checksum==='unknown'?'warning':'danger'">
          {{ label(coverage.checksum) }}
        </TTag>
      </div>
      <code v-if="coverage.digest">SHA-256 {{ coverage.digest }}</code>
      <template v-if="coverage.checksum!=='mismatch'">
        <div>{{ t('ddi.backupVersion') }} · {{ coverage.version || t('ddi.unknown') }}</div>
        <div><strong>{{ t('ddi.backupIncluded') }}</strong><p>{{ coverage.included.map(label).join(' · ') || t('ddi.backup_empty') }}</p></div>
        <div><strong>{{ t('ddi.backupExcluded') }}</strong><p>{{ coverage.excluded.map(label).join(' · ') }}</p></div>
        <strong>{{ t('ddi.backupLast') }}</strong>
        <div v-if="coverage.last" role="status">
          <span>{{ label(coverage.last.status) }} · {{ formatAPITime(coverage.last.started) }} · {{ coverage.last.duration_ms }} ms</span>
          <p v-if="coverage.last.gaps.length">{{ t('ddi.backupGaps') }} · {{ coverage.last.gaps.map(label).join(' · ') }}</p>
          <code>{{ coverage.last.id }}</code>
        </div>
        <span v-else>{{ t('ddi.backupNone') }}</span>
        <TButton v-if="perm.canWrite('backup')" theme="primary" :loading="running" @click="rehearse">{{ t('ddi.backupRehearse') }}</TButton>
      </template>
    </section>
  </ToolDrawer>
</template>

<style scoped>
.checks { display:grid; grid-template-columns:repeat(auto-fit,minmax(min(100%,292px),1fr)); gap:16px 24px }
.checks article, .details { display:flex; flex-direction:column; gap:6px; line-height:1.55; overflow-wrap:anywhere }
.checks article {border-top:1px solid var(--td-component-stroke); padding-top:12px}
.hint {color:var(--td-text-color-secondary);line-height:1.6}
p {margin:4px 0 12px}
.details {gap:14px}
.details strong {margin-right:12px}
code {font-size:12px}
</style>
