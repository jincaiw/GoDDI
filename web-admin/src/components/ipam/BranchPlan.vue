<script setup lang="ts">
import ToolDrawer from '@/components/ToolDrawer.vue';
import { computed, reactive, ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { ApiError, get, post } from '@/service/api/goddi/client';

interface Choice { kind: string; name: string; id: string; space_id?: string; site_id?: string; vlan?: number }
interface Plan { digest: string; subnet: string; pool: string; start_ip: string; end_ip: string; reverse: string; zone: string; conflicts: string[] }
const visible = defineModel<boolean>('visible',{required:true});
const { t } = useI18n();
const choices = ref<Choice[]>([]);
const work = ref(false);
const checked = ref(false);
const error = ref('');
const plan = ref<Plan>();
const form = reactive({
  space_id:'', name:'', site_id:'', vlan:0, view_id:'', cidr:'',gateway:'', exclude:'', domain:'', dns:'',
  start_ip:'', end_ip:'', lease_seconds:86400, ipam:true, pool:true,options:true,reverse:true
});
const options = (kind:string) => choices.value.filter(item=>item.kind===kind).map(item=>({label:item.name,value:item.id}));
const vlans = computed(() => choices.value
  .filter(item => item.kind==='vlan' && item.site_id===form.site_id && item.space_id===form.space_id)
  .map(item=>({label:item.vlan+' · '+item.name,value:item.vlan})));
let request=0;
function invalidate(){
  request++;
  work.value=false;
  error.value='';
  plan.value=undefined;
  checked.value=false;
}
watch(form, invalidate, {deep:true,flush:'sync'});
watch(()=>form.space_id, space=>{
  form.site_id=choices.value.find(item=>item.kind==='space'&&item.id===space)?.site_id || '';
  form.vlan=0;
});
watch(()=>form.site_id,()=>{form.vlan=0;});
watch(visible,async show=>{
  invalidate();
  if(!show)return;
  const seq=request;
  work.value=true;
  try {
    const items=await get<Choice[]>('/ddi/branch-options');
    if(seq===request) choices.value=items;
  }catch{
    if(seq===request)error.value=t('common.failed');
  }finally{
    if(seq===request)work.value=false;
  }
});
const reasons:Record<string,string>={
  no_pool:'ddi.noSuitablePool',scope:'ddi.scopeOverlap',gateway:'ddi.gwOverlap',zone:'ddi.zoneCheck',
  delegation:'ddi.delegation',overlap:'ddi.subnetOverlap'
};
const statuses:Record<string,string>={skip:'ddi.skip',review:'ddi.review',create:'ddi.create',existing:'ddi.existing'};
function parts(value:string){return value.split(/[,，;\s]+/).filter(Boolean);}
async function inspect(){
  const {ipam,pool,options:includeOptions,reverse,dns,exclude,...values}=form;
  const reviewed=plan.value?.digest;
  const seq=++request;
  error.value='';
  work.value=true;
  try{
    const result=await post<Plan>('/ddi/branch-plan',{
      ...values, dns:parts(dns), exclusions:parts(exclude), skip_ipam:!ipam,skip_pool:!pool,
      skip_options:!pool||!includeOptions,skip_reverse:!reverse,reviewed
    });
    if(seq!==request)return;
    plan.value=result;
    checked.value=Boolean(reviewed);
  }catch(err){
    if(seq!==request)return;
    plan.value=undefined;
    checked.value=false;
    const status=err instanceof ApiError?err.status:0;
    error.value=t(status===409?'ddi.stale':status===400?'ddi.badPlan':'common.failed');
  }finally{if(seq===request)work.value=false;}
}
</script>

<template>
  <ToolDrawer v-model:visible="visible" size="min(850px,100vw)" :header="t('ddi.branch')">
    <p>{{ t('ddi.readOnlyPlan') }}</p>
    <TForm label-align="top" class="branch-grid" @submit.prevent>
      <TFormItem :label="t('ipam.detail.space')"><TSelect v-model="form.space_id" :options="options('space')" filterable /></TFormItem>
      <TFormItem :label="t('ddi.site')"><TSelect v-model="form.site_id" :options="[{value:'',label:t('ddi.none')},...options('site')]" filterable /></TFormItem>
      <TFormItem label="VLAN"><TSelect v-model="form.vlan" :options="[{value:0,label:t('ddi.none')},...vlans]" /></TFormItem>
      <TFormItem :label="t('common.name')"><TInput v-model="form.name" /></TFormItem>
      <TFormItem label="IPv4 CIDR"><TInput v-model="form.cidr" placeholder="192.0.2.0/24" /></TFormItem>
      <TFormItem :label="t('ddi.gateway')"><TInput v-model="form.gateway" placeholder="192.0.2.1" /></TFormItem>
      <TFormItem class="wide" :label="t('ddi.pickSteps')">
        <TSpace break-line>
          <TCheckbox v-model="form.ipam">IPAM</TCheckbox>
          <TCheckbox v-model="form.pool">{{ t('ddi.pool') }}</TCheckbox>
          <TCheckbox v-model="form.options" :disabled="!form.pool">{{ t('ddi.option') }}</TCheckbox>
          <TCheckbox v-model="form.reverse">{{ t('ddi.reverse') }}</TCheckbox>
        </TSpace>
      </TFormItem>
      <template v-if="form.pool">
        <TFormItem class="wide" :label="t('ddi.exclude')"><TInput v-model="form.exclude" placeholder="192.0.2.2-192.0.2.10, 192.0.2.254" /></TFormItem>
        <TFormItem :label="t('dhcp.scopes.startIp')"><TInput v-model="form.start_ip" :placeholder="t('ddi.autoPool')" /></TFormItem>
        <TFormItem :label="t('dhcp.scopes.endIp')"><TInput v-model="form.end_ip" :placeholder="t('ddi.autoPool')" /></TFormItem>
        <template v-if="form.options">
          <TFormItem :label="t('ddi.leaseSeconds')"><TInputNumber v-model="form.lease_seconds" :min="60" :max="31536000" /></TFormItem>
          <TFormItem :label="t('ddi.dnsServers')"><TInput v-model="form.dns" placeholder="192.0.2.2, 192.0.2.3" /></TFormItem>
          <TFormItem :label="t('ddi.domain')"><TInput v-model="form.domain" placeholder="example.test" /></TFormItem>
        </template>
      </template>
      <TFormItem v-if="form.reverse" :label="t('ddi.view')"><TSelect v-model="form.view_id" :options="[{value:'',label:t('ddi.none')},...options('view')]" /></TFormItem>
    </TForm>
    <TAlert v-if="error" theme="error" :message="error" />
    <section v-if="plan" aria-live="polite">
      <TDescriptions :column="1" bordered size="small">
        <TDescriptionsItem label="IPAM">{{ t(statuses[plan.subnet]) }} · {{ form.cidr }}</TDescriptionsItem>
        <TDescriptionsItem :label="t('ddi.pool')">{{ t(statuses[plan.pool]) }} <span v-if="plan.start_ip">{{ plan.start_ip }} – {{ plan.end_ip }}</span></TDescriptionsItem>
        <TDescriptionsItem v-if="form.pool && form.options" :label="t('ddi.option')">
          {{ t('ddi.leaseSeconds') }} {{ form.lease_seconds }} · {{ t('ddi.gateway') }} {{ form.gateway || '—' }} · DNS {{ form.dns || '—' }} {{ form.domain }}
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('ddi.reverse')">{{ t(statuses[plan.reverse]) }} {{ plan.zone }}</TDescriptionsItem>
        <TDescriptionsItem :label="t('ddi.fingerprint')"><code>{{ plan.digest }}</code></TDescriptionsItem>
      </TDescriptions>
      <TAlert v-for="reason of plan.conflicts" :key="reason" theme="warning" :message="t(reasons[reason])" />
      <TAlert v-if="checked" theme="info" :message="t('ddi.same')" />
    </section>
    <template #footer>
      <TButton variant="text" @click="visible=false">{{ t('common.close') }}</TButton>
      <TButton :loading="work" :disabled="!form.space_id||!form.cidr||!form.name" @click="inspect">{{ t(plan?'ddi.recheck':'ddi.preview') }}</TButton>
    </template>
  </ToolDrawer>
</template>

<style scoped>
.branch-grid { display:grid;grid-template-columns:repeat(auto-fit,minmax(min(220px,100%),1fr));gap:14px;margin:16px 0; }
.branch-grid :deep(.t-form__item){margin:0;min-width:0}
.wide{grid-column:1/-1}
p,code{color:var(--td-text-color-secondary);overflow-wrap:anywhere}
section :deep(.t-alert){margin-top:12px}
</style>
