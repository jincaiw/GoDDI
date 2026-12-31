<script setup lang="ts">
import ToolDrawer from '@/components/ToolDrawer.vue';
import { computed, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { usePermission } from '@/composables/usePermission';
import { ApiError } from '@/service/api/goddi/client';
import { migrate, type BatchReceipt, type ImportKind, type ImportReview } from '@/service/api/goddi/migration';
import { inventoryOptions } from '@/service/api/goddi/inventory';
import { listDHCPScopes } from '@/service/api/goddi/dhcp';
import { listIPAMSpaces, listIPAMSubnets } from '@/service/api/goddi/ipam';
import { listDNSZones } from '@/service/api/goddi/dns';
import { formatAPITime } from '@/utils/datetime';

const props=defineProps<{initial:ImportKind}>();
const emit=defineEmits<{(e:'applied',kind:ImportKind):void}>();
const {t}=useI18n();
const perm=usePermission();
const kinds=computed<ImportKind[]>(()=>{
  const visible:ImportKind[]=[];
  if(perm.canRead('ipam')&&perm.canWrite('ipam')) visible.push('addresses','assets');
  if(perm.canRead('ipam')&&perm.canRead('dhcp')&&perm.canWrite('dhcp'))visible.push('reservations');
  if(perm.canRead('dns')&&perm.canWrite('dns'))visible.push('records');
  return visible;
});
const required:Record<ImportKind,string[]>={
  assets:['site_id','space_id','subnet_id','ip_address','mac_address','name','source','observed_at'],
  addresses:['space_id','subnet_id','ip_address'],reservations:['space_id','scope_id','ip_address','mac_address'],
  records:['zone_id','name','type','value']
};
const hints={assets:'impAssetHint',addresses:'impAddressHint',reservations:'impLeaseHint',records:'impRecordHint'};
const visible=ref(false);
const busy=ref(false);
const kind=ref<ImportKind>(props.initial);
const fields=ref<string[]>([]);
const columns=ref<string[]>([]);
const mapping=ref<Record<string,string>>({});
const defaults=ref<Record<string,string>>({});
const options=ref<Record<string,{label:string;value:string;space?:string}[]>>({});
const name=ref('');
let csv='';
const error=ref('');
const review=ref<ImportReview>();
const history=ref<BatchReceipt[]>([]);
const isMapped=computed(()=>required[kind.value].every(k=>!!mapping.value[k]||!!defaults.value[k]));
const actionLabels={create:'impCreated',conflict:'impConflicts',unchanged:'impSame'};
const actions=['conflict','create','unchanged'] as const;
const view=ref<typeof actions[number]>('create');
const rows=computed(()=>review.value?.rows?.filter(r=>r.action===view.value)||[]);
const text=(k:string)=>t(`ddi.imp_${k}`);
function selectOptions(field:string){
  return options.value[field]?.filter(item=>!item.space||!defaults.value.space_id||defaults.value.space_id===item.space)??[];
}

function clearFile(){
  csv='';name.value='';columns.value=[];mapping.value={};defaults.value={};review.value=undefined;error.value='';
}
function close(){
  if(busy.value)return;
  clearFile();
  visible.value=false;
}
function change(field:string,type:'mapping'|'defaults'){
  review.value=undefined;
  error.value='';
  const target = type === 'defaults' ? mapping : defaults;
  target.value = Object.fromEntries(Object.entries(target.value).filter(([key]) => key !== field));
  if(field==='space_id')delete defaults.value.subnet_id;
}
async function open(next:ImportKind){
  if(busy.value||!kinds.value.includes(next))return;
  visible.value=true;busy.value=true;
  kind.value=next;clearFile();
  fields.value=[];history.value=[];options.value={};
  const params={page:1,page_size:500};
  try{
    const prev=await migrate(next,'history');
    history.value=prev.history??[];fields.value=prev.fields??[];
    if(next==='records'){
      options.value.zone_id=(await listDNSZones(params)).data.map(z=>({label:z.name,value:z.id}));
    }else{
      options.value.space_id=(await listIPAMSpaces(params)).data.map(s=>({label:s.name,value:s.id}));
      if(next==='assets'){options.value.site_id=(await inventoryOptions()).filter(x=>x.kind==='site').map(s=>({label:s.name,value:s.id}))}
      if(next==='addresses'||next==='assets'){
        options.value.subnet_id=(await listIPAMSubnets(params)).data.map(n=>({label:n.name+' · '+n.cidr,value:n.id,space:n.space_id}));
      }else{
        options.value.scope_id=(await listDHCPScopes(params)).data.map(s=>({label:s.name+' · '+s.subnet,value:s.id}));
      }
    }
  }catch{error.value=t('common.failed')}
  finally{busy.value=false}
}
async function choose(event:Event){
  const el=event.target as HTMLInputElement;
  const file=el.files?.[0];
  if(!file||busy.value)return;
  el.value='';
  clearFile();busy.value=true;
  try{
    if(!file.size||file.size>768*1024)throw new Error();
    csv=new TextDecoder('utf-8',{fatal:true,ignoreBOM:true}).decode(await file.arrayBuffer());
    const data=await migrate(kind.value,'columns',{csv});
    name.value=file.name;columns.value=data.columns??[];fields.value=data.fields??[];
    for(const field of fields.value){
      const match=columns.value.find(c=>c.toLowerCase()===field);
      if(match)mapping.value[field]=match;
    }
  }catch{clearFile();error.value=t('ddi.impRejected')}
  finally{busy.value=false}
}
function clean(input:Record<string,string>){
  return Object.fromEntries(Object.entries(input).filter(([,v])=>!!v));
}
async function submit(commit:boolean){
  if(busy.value||!csv||!isMapped.value)return;
  const digest=commit?review.value?.digest:undefined;
  if(commit&&(!digest||review.value?.conflicts||review.value?.applied))return;
  busy.value=true;error.value='';
  try{
    const data=await migrate(kind.value,commit?'commit':'review',{csv,mapping:clean(mapping.value),defaults:clean(defaults.value),digest});
    review.value=data;
    view.value=data.conflicts?'conflict':data.created?'create':'unchanged';
    if(data.applied){
      if(data.receipt)history.value=[data.receipt,...history.value.filter(r=>r.id!==data.receipt?.id)].slice(0,10);
      if(!data.replayed)emit('applied',kind.value);
    }
  }catch(err){
    review.value=undefined;
    const status=err instanceof ApiError?err.status:0;
    if(status===409)error.value=t('ddi.impStale');
    else if(status===503&&kind.value==='reservations')error.value=t('ddi.impUnavailable');
    else error.value=status===400?t('ddi.impRejected'):t('common.failed');
  }finally{busy.value=false}
}
function download(content:string,suffix:string){
  const url=URL.createObjectURL(new Blob(['\ufeff',content],{type:'text/csv;charset=utf-8'}));
  const a=document.createElement('a');a.href=url;a.download='goddi-'+kind.value+'-'+suffix+'.csv';a.click();URL.revokeObjectURL(url);
}
</script>

<template>
  <TButton v-if="kinds.includes(initial)" variant="outline" @click="open(initial)">{{ t('ddi.importCSV') }}</TButton>
  <ToolDrawer :visible="visible" :header="t('ddi.importCSV')" size="min(800px,100vw)" @close="close">
    <section class="wizard">
      <div class="controls">
        <TSelect :value="kind" :disabled="busy" :options="kinds.map(k=>({label:text(k),value:k}))" :aria-label="t('ddi.impKind')" style="width:215px" @change="(v: unknown)=>open(v as ImportKind)" />
        <label class="picker">{{ t('ddi.impFile') }}<input type="file" accept=".csv,text/csv" :disabled="busy" @change="choose" /></label>
        <TButton v-if="fields.length" variant="text" @click="download(fields.join(',')+'\n','template')">{{ t('ddi.impTemplate') }}</TButton>
      </div>
      <p>{{ t('ddi.impHelp') }} {{ t(`ddi.${hints[kind]}`) }}</p>
      <div v-if="busy" role="status">{{ t('common.loading') }}</div>
      <details v-if="columns.length" :open="!review">
        <summary>{{ t('ddi.impMap') }} · {{ name }}</summary>
        <p>{{ t('ddi.impMapHint') }}</p>
        <div v-for="field in fields" :key="field" class="field">
          <span>{{ text(field) }}{{ required[kind].includes(field)?' *':'' }}</span>
          <TSelect v-model="mapping[field]" clearable filterable :aria-label="text(field)" :disabled="busy" :placeholder="t('ddi.impColumn')" :options="columns.map(c=>({label:c,value:c,disabled:Object.values(mapping).includes(c)&&mapping[field]!==c}))" @change="change(field,'mapping')" />
          <TSelect v-if="field.endsWith('_id')" v-model="defaults[field]" clearable filterable :disabled="busy" :aria-label="text(field)+' '+t('ddi.impTarget')" :placeholder="t('ddi.impTarget')" :options="selectOptions(field)" @change="change(field,'defaults')" />
        </div>
      </details>
      <div v-if="error" role="alert">{{ error }}</div>
      <div v-if="columns.length" class="controls">
        <TButton :theme="review?'default':'primary'" :disabled="!isMapped||busy" @click="submit(false)">{{ t('ddi.impReview') }}</TButton>
        <TButton v-if="review?.created&&!review.conflicts&&!review.applied" theme="primary" :loading="busy" @click="submit(true)">{{ t('ddi.impCommit') }} · {{ review.created }}</TButton>
        <TButton v-if="review?.errors_csv" variant="outline" @click="download(review.errors_csv,'errors')">{{ t('ddi.impDownload') }}</TButton>
      </div>
      <template v-if="review">
        <div v-if="review.applied" role="status">{{ t(review.replayed?'ddi.impReplay':'ddi.impApplied') }} · {{ review.receipt?.id }}</div>
        <div class="controls">
          <TButton v-for="action in actions" :key="action" size="small" :variant="view===action?'base':'outline'" :theme="view===action?'primary':'default'" @click="view=action">
            {{ t(`ddi.${actionLabels[action]}`) }} · {{ action==='create'?review.created:action==='conflict'?review.conflicts:review.unchanged }}
          </TButton>
        </div>
        <div v-if="rows.length" class="list">
          <table>
            <thead><tr><th>{{ t('ddi.impLine') }}</th><th>{{ t('ddi.impObject') }}</th><th>{{ t('ddi.impTarget') }}</th><th>{{ t('ddi.impResult') }}</th></tr></thead>
            <tbody>
              <tr v-for="row in rows" :key="row.line">
                <td>{{ row.line }}</td><td>{{ row.label }}</td><td>{{ row.target }}</td>
                <td>{{ row.issue?text(row.field||'csv')+' · '+text(row.issue):t(`ddi.${actionLabels[row.action]}`) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
      <section v-if="history.length">
        <h3>{{ t('ddi.impRecent') }}</h3>
        <details v-for="item in history" :key="item.id">
          <summary>{{ formatAPITime(new Date(item.committed_at).toISOString()) }} · {{ t('ddi.impCreated') }} {{ item.created }} · {{ item.id.slice(0,8) }}</summary>
          <p>{{ t('ddi.impUndo') }}</p>
          <div v-for="step in item.steps" :key="step.line">{{ step.line }} · {{ text(step.undo) }} · <code>{{ step.resource }}</code></div>
        </details>
      </section>
    </section>
  </ToolDrawer>
</template>

<style scoped>
.wizard {display:grid;gap:16px;min-width:0;overflow-wrap:anywhere}
.controls,.field{display:flex;align-items:center;flex-wrap:wrap;gap:10px}
.field{display:grid;grid-template-columns:minmax(110px,1fr) repeat(2,minmax(0,1.6fr));margin-block:8px}
.picker{position:relative;display:inline-flex;align-items:center;height:32px;padding:0 14px;border:1px solid var(--td-component-stroke);border-radius:var(--td-radius-default);cursor:pointer}
.picker:focus-within{outline:2px solid var(--td-brand-color)}
.picker input{position:absolute;inset:0;width:100%;opacity:0;cursor:pointer}
p{color:var(--td-text-color-secondary);line-height:1.65;margin:4px 0}
details{border-top:1px solid var(--td-component-stroke);padding:12px 0}
summary{cursor:pointer;font-weight:500}
[role=alert]{color:var(--td-error-color)}
.list{max-height:360px;overflow:auto}
table{width:100%;border-collapse:collapse;text-align:left}
th,td{padding:9px;border-bottom:1px solid var(--td-component-stroke)}
th{background:var(--td-bg-color-secondarycontainer);position:sticky;top:0}
@media(max-width:600px){.field{grid-template-columns:1fr 1fr}.field span{grid-column:1/-1}}
</style>
