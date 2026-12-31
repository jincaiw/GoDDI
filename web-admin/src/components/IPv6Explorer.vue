<script setup lang="ts">
import ToolDrawer from '@/components/ToolDrawer.vue';
import { computed, reactive, ref, shallowRef } from 'vue';
import { useI18n } from 'vue-i18n';
import { usePermission } from '@/composables/usePermission';
import { dhcpLeaseStatusLabel } from '@/composables/useDhcpStatusLabels';
import { formatAPITimeWithUTC } from '@/utils/datetime';
import { bindingHistory, prefixPlan, type Bindings, type PrefixPlan } from '@/service/api/goddi/ipv6';

type View = 'tree' | 'bindings';
const props = defineProps<{ initial: View }>();
const { t, locale } = useI18n();
const perm = usePermission();
const visible = ref(false);
const tab = ref<View>(props.initial);
const plan = shallowRef<PrefixPlan>();
const bindings = shallowRef<Bindings>();
const busy = ref(false);
const failed = ref(false);
const page = ref(1);
const filter = ref('');
const filters = reactive({ resource: '', duid: '', iaid: '' });
const selected = computed(() => plan.value?.prefixes.find(n => n.id === plan.value?.selected));
const spaceOptions = computed(() => plan.value?.spaces.map(s => ({ value: s.id, label: s.name })) || []);
const nodes = computed(() => {
  const term = filter.value.trim().toLowerCase();
  return plan.value?.prefixes.filter(n => !term || (n.cidr + ' ' + n.name).toLowerCase().includes(term)) || [];
});
const bits = computed(() => {
  const start = Number(selected.value?.cidr.split('/')[1] || 128) + 1;
  return Array.from({ length: 129 - start }, (_, i) => ({ label: '/' + (start + i), value: start + i }));
});
function number(value?: string) {
  return value === undefined ? '—' : BigInt(value).toLocaleString(locale.value);
}
function timestamp(value?: string) {
  return formatAPITimeWithUTC(value, '—', true);
}
function label(value: string) {
  if (value === 'reserved') return t('ddi.v6Reserved');
  return ['active', 'offered', 'expired', 'released', 'conflict'].includes(value) ? dhcpLeaseStatusLabel(t, value) : t('ddi.unknown');
}

let epoch = 0;
async function load(space?: string, id?: string, length?: number, current = 1) {
  const ours = ++epoch;
  failed.value = false;
  busy.value = true;
  try {
    if (tab.value === 'tree') {
      const result = await prefixPlan(space, id, length);
      if (ours !== epoch) return;
      if (plan.value?.space_id !== result.space_id) filter.value = '';
      plan.value = result;
    } else {
      const result = await bindingHistory(filters, current);
      if (ours !== epoch) return;
      page.value = current;
      bindings.value = result;
    }
  } catch {
    if (ours === epoch) failed.value = true;
  } finally {
    if (ours === epoch) busy.value = false;
  }
}
function refresh() {
  void load(plan.value?.space_id, plan.value?.selected, plan.value?.child_bits || undefined, page.value);
}
function open(view: View) {
  if (!visible.value) {
    filter.value = '';
    Object.assign(filters, { resource: '', duid: '', iaid: '' });
    plan.value = undefined;
    bindings.value = undefined;
  }
  visible.value = true;
  tab.value = view;
  void load();
}
function close() {
  epoch++;
  visible.value = false;
}
</script>

<template>
  <TButton v-if="perm.canRead(initial === 'tree' ? 'ipam' : 'dhcp')" variant="outline" data-testid="ipv6-open" @click="open(initial)">
    {{ initial === 'tree' ? t('ddi.v6Tree') : t('ddi.v6Usage') }}
  </TButton>
  <ToolDrawer :visible="visible" :header="t('ddi.v6Title')" size="min(860px, 100vw)" @close="close">
    <div class="explorer" data-testid="ipv6-explorer" :aria-busy="busy">
      <div class="tools">
        <div class="tabs">
          <button v-if="perm.canRead('ipam')" type="button" :aria-pressed="tab === 'tree'" @click="open('tree')">{{ t('ddi.v6Tree') }}</button>
          <button v-if="perm.canRead('dhcp')" type="button" :aria-pressed="tab === 'bindings'" @click="open('bindings')">{{ t('ddi.v6Usage') }}</button>
        </div>
        <TButton variant="text" :loading="busy" @click="refresh">{{ t('ddi.v6Refresh') }}</TButton>
      </div>
      <TAlert v-if="failed" theme="error" :message="t('ddi.v6Invalid')" />
      <template v-if="tab === 'tree'">
        <div v-if="plan?.spaces.length" class="split">
          <div class="tree">
            <TSelect :value="plan.space_id" :options="spaceOptions" filterable :placeholder="t('ddi.v6Space')" @change="load(String($event))" />
            <TInput v-model="filter" clearable :placeholder="t('ddi.v6Filter')" />
            <nav :aria-label="t('ddi.v6Tree')">
              <button
                v-for="node in nodes" :key="node.id" type="button" :aria-current="node.id === plan.selected ? 'true' : undefined"
                :style="{ paddingInlineStart: (12 + (filter ? 0 : Math.min(node.depth, 6) * 14)) + 'px' }"
                @click="load(plan.space_id, node.id)"
              >
                <code>{{ node.cidr }}</code>
                <span>{{ node.name }}</span>
              </button>
              <p v-if="!nodes.length">{{ t('ddi.v6NoResult') }}</p>
            </nav>
          </div>
          <section v-if="selected && !failed && !busy" class="plan">
            <h3><code>{{ selected.cidr }}</code></h3>
            <p>{{ selected.name }}</p>
            <TAlert v-if="plan.blocked" theme="info" :message="t(`ddi.v6Blocked_${plan.blocked}`)" />
            <template v-else>
              <div class="length">
                <span>{{ t('ddi.v6Length') }}</span>
                <TSelect :value="plan.child_bits" :options="bits" style="width: 110px" @change="load(plan.space_id, plan.selected, Number($event))" />
              </div>
              <div class="metrics">
                <div>{{ t('ddi.v6Free') }}<strong>{{ number(plan.available) }}</strong></div>
                <div>{{ t('ddi.v6Total') }}<strong>{{ number(plan.total) }}</strong></div>
              </div>
              <p>{{ t(`ddi.v6Basis_${plan.basis}`) }}</p>
              <h4>{{ t('ddi.v6Sample') }}</h4>
              <div class="samples">
                <code v-for="child in plan.candidates" :key="child">{{ child }}</code>
                <p v-if="!plan.candidates.length">{{ t('ddi.v6Unavailable') }}</p>
              </div>
              <p>{{ t('ddi.v6Notice') }}</p>
            </template>
          </section>
        </div>
        <TAlert v-else-if="!failed && !busy" theme="info" :message="t('ddi.v6NoSpace')" />
      </template>
      <template v-else>
        <div v-if="bindings" class="source">
          <TTag theme="warning" variant="light">{{ t('ddi.v6Experiment') }}</TTag>
          <span>{{ t(`ddi.v6Source_${bindings.source}`) }}</span>
        </div>
        <template v-if="bindings && ['lab', 'stopped'].includes(bindings.source)">
          <form class="query" @submit.prevent="load()">
            <label>
              <span>{{ t('ddi.v6Resource') }}</span>
              <TInput v-model="filters.resource" placeholder="2001:db8::/56" clearable />
            </label>
            <label>
              <span>{{ t('ddi.v6DUID') }}</span>
              <TInput v-model="filters.duid" placeholder="00:03:00:01:…" clearable />
            </label>
            <label>
              <span>{{ t('ddi.v6IAID') }}</span>
              <TInput v-model="filters.iaid" placeholder="0 – 4294967295" clearable />
            </label>
            <TButton type="submit" :loading="busy">{{ t('common.search') }}</TButton>
          </form>
          <template v-if="!failed && !busy">
            <div class="metrics">
              <div>{{ t('ddi.v6Assigned') }}<strong>{{ bindings.addresses }}</strong></div>
              <div>{{ t('ddi.v6Delegated') }}<strong>{{ bindings.prefixes }}</strong></div>
            </div>
            <p v-if="!bindings.items.length">{{ t('ddi.v6NoResult') }}</p>
            <details v-for="item in bindings.items" :key="item.id" class="entry">
              <summary>
                <code>{{ item.kind === 'na' ? 'IA_NA' : 'IA_PD' }}</code>
                <b>{{ item.resource }}</b>
                <span>IAID {{ item.iaid }}</span>
                <TTag :theme="item.status === 'active' ? 'success' : 'default'" variant="light">{{ label(item.status) }}</TTag>
              </summary>
              <dl>
                <dt>DUID</dt><dd><code>{{ item.duid }}</code></dd>
                <dt>{{ t('ddi.v6Pool') }}</dt><dd>{{ item.pool_id ? item.scope_id + ' / ' + item.pool_id : t('ddi.v6Legacy') }}</dd>
                <dt>{{ t('ddi.v6Grant') }}</dt><dd>{{ timestamp(item.since) }}</dd>
                <dt>{{ t('ddi.v6Valid') }}</dt><dd>{{ timestamp(item.valid_end) }}</dd>
                <dt>{{ t('ddi.v6Updated') }}</dt><dd>{{ timestamp(item.changed) }} · {{ t('ddi.v6Generation', { number: item.generation }) }}</dd>
              </dl>
            </details>
            <TPagination
              v-if="bindings.total > 50" :current="page" :total="bindings.total" :page-size="50" :show-page-size="false"
              @current-change="load(undefined, undefined, undefined, $event)"
            />
          </template>
        </template>
        <details class="support" open>
          <summary>{{ t('ddi.v6Support') }}</summary>
          <p>{{ t('ddi.v6Direct') }}</p><p>{{ t('ddi.v6Relay') }}</p><p>{{ t('ddi.v6DDNS') }}</p>
        </details>
      </template>
    </div>
  </ToolDrawer>
</template>

<style scoped>
.explorer { display: grid; gap: 18px; min-width: 0; overflow-wrap: anywhere; font-size: 14px; }
.tools, .source, .tabs, .length { display: flex; flex-wrap: wrap; gap: 10px; align-items: center; }
.tools, .length { justify-content: space-between; }
button, summary { cursor: pointer; color: inherit; }
.tabs { background: var(--td-bg-color-secondarycontainer); padding: 4px; border-radius: 8px; gap: 0; }
.tabs button, nav button { border: 0; background: transparent; border-radius: 6px; font: inherit; padding: 7px 12px; }
.tabs button[aria-pressed="true"] { color: var(--td-brand-color); background: var(--td-bg-color-container); font-weight: 600; }
.split { display: grid; gap: 24px; grid-template-columns: minmax(210px, 35%) minmax(0, 1fr); }
.tree, .plan { display: grid; align-content: start; gap: 12px; min-width: 0; }
nav { overflow-y: auto; max-height: min(60vh, 540px); }
nav button { width: 100%; text-align: left; padding-block: 10px; }
nav button:hover { background: var(--td-bg-color-secondarycontainer); }
nav button[aria-current] { background: var(--td-brand-color-light); color: var(--td-brand-color); }
nav span, p, dt { display: block; line-height: 1.65; color: var(--td-text-color-secondary); font-size: 13px; }
h3, h4, p, dd { margin: 0; }
h3 { font-size: 20px; }
h4 { font-size: 14px; }
.samples, .metrics { display: grid; gap: 10px; grid-template-columns: repeat(auto-fit, minmax(min(165px, 100%), 1fr)); }
.samples { grid-template-columns: repeat(auto-fit, minmax(min(209px, 100%), 1fr)); }
.samples code, .metrics div { background: var(--td-bg-color-secondarycontainer); border-radius: 8px; padding: 12px; }
.metrics div { color: var(--td-text-color-secondary); font-size: 13px; }
.metrics strong { display: block; font-size: 21px; line-height: 1.45; font-variant-numeric: tabular-nums; color: var(--td-text-color-primary); }
.metrics div:first-child strong { color: var(--td-brand-color); }
.query, .entry summary { display: grid; grid-template-columns: 2fr 1.8fr 1.2fr auto; gap: 10px; align-items: center; }
.query { align-items: end; }
.query label { min-width: 0; }
.query label span { display: block; margin-bottom: 5px; color: var(--td-text-color-secondary); font-size: 13px; }
.entry summary { grid-template-columns: auto 2fr 1fr auto; }
.entry summary :deep(.t-tag) { justify-self: start; }
.entry { border-bottom: 1px solid var(--td-component-stroke); padding-bottom: 12px; }
dl { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 8px 22px; margin: 10px 0 0; }
.support { padding-top: 12px; border-top: 1px solid var(--td-component-stroke); }
.support summary { font-weight: 600; margin-bottom: 10px; }
.support p + p { margin-top: 6px; }
@media (max-width: 760px) {
  .split, .query { grid-template-columns: minmax(0, 1fr); }
  nav { max-height: 170px; }
  .entry summary { grid-template-columns: 1fr 2fr; }
}
</style>
