<script setup lang="ts">
import ToolDrawer from '@/components/ToolDrawer.vue';
import { computed,ref } from 'vue';
import {useI18n} from 'vue-i18n';
import {usePermission} from '@/composables/usePermission';
import {ipamStatusLabel} from '@/composables/useIpamLifecycle';
import { ApiError } from '@/service/api/goddi/client';
import {
  inventoryOptions,fetchInventory,reviewInventory,type InventoryOption,type InventoryPage,type InventoryRow,type ReviewAction
} from '@/service/api/goddi/inventory';
import MigrationWizard from '@/components/MigrationWizard.vue';
import {formatAPITime} from '@/utils/datetime';

const {t,te}=useI18n();
const perm=usePermission();
const visible=ref(false);
const busy=ref(false);
const options=ref<InventoryOption[]>([]);
const site=ref('');
const space=ref('');
const ip=ref('');
const cursors=ref(['']);
const page=ref<InventoryPage>();
const differences=ref(false);
const active=ref<InventoryRow>();
const action=ref<ReviewAction>('confirm');
const until=ref('');
const note=ref('');
const owner=ref('');
const error=ref('');
const sites=computed(()=>[{label:t('ddi.invAllSites'),value:''},...options.value.filter(x=>x.kind==='site').map(x=>({label:x.name,value:x.id}))]);
const spaces=computed(()=>options.value.filter(x=>x.kind==='space'&&(!site.value||site.value===x.site_id||options.value.some(link=>link.kind==='link'&&link.site_id===site.value&&link.space_id===x.id))).map(x=>({label:x.name,value:x.id})));
const items=computed(()=>(page.value?.rows??[]).filter(row=>!differences.value||['conflict','unplanned'].includes(row.state)));
const time=(ms:number)=>formatAPITime(new Date(ms).toISOString());
function label(value:string|undefined){
  const key=`ddi.inv_${value}`;
  return te(key)?t(key):t('ddi.unknown');
}
let generation=0;
async function load(next=['']){
  const current=++generation;
  error.value='';active.value=undefined;page.value=undefined;
  if(!space.value){busy.value=false;return}
  busy.value=true;
  try{
    const data=await fetchInventory(space.value,next[next.length-1],ip.value.trim());
    if(current===generation){page.value=data;cursors.value=next}
  }catch{if(current===generation)error.value=t('common.failed')}
  finally{if(current===generation)busy.value=false}
}
function changeSite(){
  space.value=spaces.value[0]?.value??'';
  ip.value='';
  void load();
}
async function open(){
  const current=++generation;
  busy.value=true;page.value=undefined;active.value=undefined;visible.value=true;site.value='';space.value='';error.value='';
  try{
    const data=await inventoryOptions();
    if(current!==generation)return;
    options.value=data;
    changeSite();
  }catch{if(current===generation){error.value=t('common.failed');busy.value=false}}
}
function start(row:InventoryRow){
  active.value=row;
  action.value='confirm';
  owner.value=row.review?.owner||row.owner;
  note.value='';until.value='';error.value='';
}
async function decide(){
  const row=active.value;
  if(!row||busy.value||!perm.canWrite('ipam'))return;
  const expires=action.value==='ignore'?new Date(until.value).getTime():0;
  if(action.value==='ignore'?(!note.value.trim()||!Number.isFinite(expires)||expires<=Date.now()):!owner.value.trim()){
    error.value=t('ddi.impInvalid');return;
  }
  busy.value=true;
  try{
    await reviewInventory(row,action.value,owner.value.trim(),note.value.trim(),expires);
    await load(cursors.value);
  }catch(err){
    if(err instanceof ApiError&&err.status===409){await load(cursors.value);error.value=t('ddi.invNew')}
    else error.value=t('common.failed');
  }finally{busy.value=false}
}
</script>

<template>
  <TButton v-if="perm.canRead('ipam')&&perm.canRead('dhcp')" variant="outline" @click="open">{{ t('ddi.invTitle') }}</TButton>
  <ToolDrawer :visible="visible" size="min(1080px,100vw)" :header="t('ddi.invTitle')" @close="visible=false;generation++">
    <section class="audit">
      <div class="filters">
        <TSelect v-model="site" :options="sites" :disabled="busy" filterable :aria-label="t('ddi.site')" @change="changeSite" />
        <TSelect v-model="space" :options="spaces" :disabled="busy" filterable :placeholder="t('ddi.invSelectSpace')" :aria-label="t('ddi.invSelectSpace')" @change="load()" />
        <TInput v-model="ip" :placeholder="t('ddi.invSearch')" clearable @enter="load()" @clear="load()" />
        <TButton variant="outline" :loading="busy" @click="load()">{{ t('common.refresh') }}</TButton>
        <MigrationWizard initial="assets" @applied="load()" />
      </div>
      <div class="context">
        <span>{{ t('ddi.invIntro',{hours:page?.window_hours??24}) }}</span>
        <TCheckbox v-model="differences">{{ t('ddi.invOnlyIssues') }}</TCheckbox>
      </div>
      <p v-if="error&&!active" role="alert">{{ error }}</p>
      <TEmpty v-if="!busy&&!items.length&&!error" :description="t('ddi.invEmpty')" />
      <div v-else-if="items.length" class="panes">
        <article v-for="row in items" :key="row.ip_address">
          <div>
            <h3>{{ row.ip_address }}</h3>
            <small>{{ row.site||t('ddi.invNotLinked') }} · {{ row.space }}</small>
            <div v-if="row.cidr">{{ row.cidr }}</div>
            <div v-if="row.vlan">VLAN {{ row.vlan }} {{ row.vlan_name }}</div>
            <div>{{ row.planned?ipamStatusLabel(t,row.planned):t('ddi.invNoPlan') }}</div>
            <div>{{ [row.name,row.mac,row.owner].filter(Boolean).join(' · ') }}</div>
          </div>
          <div>
            <small>{{ t('ddi.invSignals') }}</small>
            <div v-if="!row.dhcp&&!row.sources.length">{{ t('ddi.unknown') }}</div>
            <details v-if="row.dhcp">
              <summary>DHCP · {{ label(row.dhcp.action) }} · {{ time(row.dhcp.at) }} {{ row.dhcp.recent?'':t('ddi.invOld') }}</summary>
              <div>{{ row.dhcp.name }} {{ row.dhcp.mac }}</div>
              <div v-if="row.dhcp.source==='projection'">{{ t('ddi.invProjection') }}</div>
              <code>{{ row.dhcp.id }}</code>
            </details>
            <details v-for="obs in row.sources" :key="obs.id">
              <summary>{{ obs.source }} · {{ obs.name }} · {{ time(obs.at) }} {{ obs.recent?'':t('ddi.invOld') }}</summary>
              <div>{{ obs.site }} · {{ obs.mac }}</div>
              <div>{{ t('ddi.invCatalog') }} · {{ obs.asset_name }} {{ obs.asset_mac }}</div>
              <code>{{ t('ddi.invReference') }} · {{ obs.reference }}</code>
            </details>
            <p v-if="row.truncated">{{ t('ddi.invTooMany') }}</p>
          </div>
          <div>
            <TTag :theme="row.state==='consistent'?'success':row.state==='conflict'?'danger':row.state==='unplanned'?'warning':'default'" variant="light">{{ label(row.state) }}</TTag>
            <div v-if="row.review">
              <span>{{ label(row.review.action) }} · {{ row.review.owner }}</span>
              <div v-if="!row.review.current">{{ t('ddi.invNew') }}</div>
              <small v-if="row.review.until_ms">{{ time(row.review.until_ms) }}</small>
              <p>{{ row.review.note }}</p>
            </div>
            <TButton v-if="perm.canWrite('ipam')&&!row.truncated" size="small" variant="text" theme="primary" @click="start(row)">{{ t('ddi.invReview') }}</TButton>
          </div>
        </article>
      </div>
      <div v-if="page" class="context">
        <span>{{ time(page.as_of) }}</span>
        <TSpace>
          <TButton variant="outline" :disabled="busy||cursors.length<2" @click="load(cursors.slice(0,-1))">{{ t('ddi.invPrevious') }}</TButton>
          <TButton variant="outline" :disabled="busy||!page.next" @click="load([...cursors,page.next||''])">{{ t('ddi.invNext') }}</TButton>
        </TSpace>
      </div>
    </section>
  </ToolDrawer>
  <TDialog v-if="active" :visible="!!active" :header="t('ddi.invReview')+' · '+active?.ip_address" :confirm-btn="{loading:busy}" @confirm="decide" @close="active=undefined;error=''">
    <TForm label-align="top">
      <TFormItem :label="t('ddi.invStatus')">
        <TSelect v-model="action" :options="['confirm','handoff','ignore'].map(value=>({value,label:label(value)}))" />
      </TFormItem>
      <TFormItem v-if="action==='ignore'" :label="t('ddi.invDeadline')"><input v-model="until" type="datetime-local" /></TFormItem>
      <TFormItem v-else :label="t('ddi.invAssignee')"><TInput v-model="owner" :maxlength="128" /></TFormItem>
      <TFormItem :label="t('ddi.invReason')"><TInput v-model="note" :maxlength="512" /></TFormItem>
    </TForm>
    <p v-if="error" role="alert">{{ error }}</p>
  </TDialog>
</template>

<style scoped>
.audit,.panes{display:grid;gap:14px;overflow-wrap:anywhere}
.filters {display:flex;align-items:center;gap:8px;flex-wrap:wrap}
.filters>:is(.t-select__wrap,.t-input__wrap){flex:1;min-width:150px}
.context{display:flex;justify-content:space-between;gap:12px;align-items:center;flex-wrap:wrap}
.context,small,code{color:var(--td-text-color-secondary);font-size:13px}
.panes{gap:0}
article{display:grid;grid-template-columns:1fr 1.4fr minmax(180px,.85fr);gap:18px;line-height:1.65;border-top:1px solid var(--td-component-stroke);padding-block:16px}
article>div{display:flex;align-items:flex-start;flex-direction:column;gap:4px}
h3,p{margin:0}
h3{font-size:16px;font-variant-numeric:tabular-nums}
summary{cursor:pointer}
[role=alert]{color:var(--td-error-color)}
@media(max-width:700px){article{grid-template-columns:1fr;gap:8px}}
</style>
