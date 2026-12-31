<script setup lang="ts">
import { recentLogWindow } from '@/utils/datetime';
import { computed, h, onMounted, ref } from 'vue';
import { usePermission } from '@/composables/usePermission';
import { useI18n } from 'vue-i18n';
import type { PrimaryTableCol } from 'tdesign-vue-next';
import {
  getDNSStats,
  getDashboardStats,
  getDashboardTop,
  type HourlyDNSStats, type DashboardStats,
  type StatsResponse,
  type TopStats
} from '@/service/api/goddi/dns';
import { getDataPlaneStatus } from '@/service/api/goddi/dataplane';
import {ipamStatusLabel} from '@/composables/useIpamLifecycle';
import { listAuditLogs, type AuditLog } from '@/service/api/goddi/logs';
import ConfigReplicationAlert from '@/components/ConfigReplicationAlert.vue';
import DashboardSparkline from '@/components/DashboardSparkline.vue';
import DashboardTrend from '@/components/DashboardTrend.vue';
import StatsTrendChart from '@/components/StatsTrendChart.vue';
import DashboardChart from '@/components/DashboardChart.vue';

defineOptions({ name: 'DashboardPage' });

const { t, locale } = useI18n();

const stats = ref({ dnsQueries: 0, cacheHitRate: 0, activeLeases: 0, ipamUsage: 0 });
const summary = ref<DashboardStats>();
const pending=ref<number>();
const capacity=computed(()=>summary.value?.capacity);
const low=computed(()=>summary.value?.lowest_free);
const statusDetails=computed(() => {
 const c=capacity.value?.ipv4;
 if(!c)return [];
 return (['used','static','dhcp','reserved','gateway','excluded','conflict','unknown','available'] as const).map(status=>({status,count:c[status],label:ipamStatusLabel(t,status)}));
});
async function loadPending(){
 try{
  const {planes}=await getDataPlaneStatus();
  const counts=planes.flatMap(plane=>Object.values(plane.details?.pending??{}));
  pending.value=counts.length ? counts.reduce((n,v)=>n+v,0) : undefined;
 }catch{pending.value=undefined}
}
const chartReady = ref(false);
const chartData = ref<{ hours: string[]; queries: number[] }>({ hours: [], queries: [] });
const dashboardError = ref('');
const topError = ref('');
const statsError = ref('');
const auditError = ref('');

function errorText(err: unknown): string {
  return err instanceof Error ? err.message : t('common.failed');
}

function rcodeLabel(key: string) {
  const keys: Record<string, string> = {
    total: 'dashboard.statsTotal',
    noerror: 'dashboard.statsNoError',
    nxdomain: 'dashboard.statsNxDomain',
    servfail: 'dashboard.statsServFail',
    refused: 'dashboard.statsRefused'
  };
  return t((keys[key] || 'dashboard.rcodesOther') as any);
}

const topRange = ref<'hour' | 'day' | 'week'>('hour');
const topRangeOptions = computed(() => [
  { label: t('dashboard.hour'), value: 'hour' },
  { label: t('dashboard.day'), value: 'day' },
  { label: t('dashboard.week'), value: 'week' }
]);
const topStats = ref<TopStats>({
  range: 'hour',
  top_clients: [],
  top_domains: [],
  top_blocked: [],
  rcodes: { total: 0, noerror: 0, nxdomain: 0, servfail: 0, refused: 0, other: 0 }
});

let topStatsRequest = 0;
async function loadTop() {
  const id = ++topStatsRequest;
  topError.value = '';
  try {
    const result = await getDashboardTop(topRange.value, 10);
    if (id === topStatsRequest) topStats.value = result;
  } catch (err) {
    if (id === topStatsRequest) topError.value = errorText(err);
  }
}

const statsRange = ref<'hour' | 'day' | 'week' | 'month' | 'year'>('day');
const statsRangeOptions = computed(() => [
  { label: t('dashboard.hour'), value: 'hour' },
  { label: t('dashboard.day'), value: 'day' },
  { label: t('dashboard.week'), value: 'week' },
  { label: t('dashboard.month'), value: 'month' },
  { label: t('dashboard.year'), value: 'year' }
]);
const ltStats = ref<StatsResponse | null>(null);

let ltStatsRequest = 0;
async function loadLongTermStats() {
  const id = ++ltStatsRequest;
  statsError.value = '';
  try {
    const result = await getDNSStats({ range: statsRange.value });
    if (id === ltStatsRequest) ltStats.value = result;
  } catch (err) {
    if (id === ltStatsRequest) statsError.value = errorText(err);
  }
}

const cacheSeries = computed(() =>
  (ltStats.value?.series ?? []).map(point => (point.total > 0 ? Math.round((point.cached / point.total) * 100) : 0))
);

function trendOf(values: number[]): string {
  const positive = values.filter(value => Number(value) > 0);
  if (positive.length < 2) return '';
  const first = positive[0];
  const last = positive[positive.length - 1];
  const rate = ((last - first) / first) * 100;
  return `${rate >= 0 ? '+' : ''}${rate.toFixed(1)}%`;
}

const dnsTrend = computed(() => trendOf(chartData.value.queries));
const cacheTrend = computed(() => trendOf(cacheSeries.value));

function rankCell(h2: typeof h, row: Record<string, unknown>) {
  const index = Number(row.rankIndex ?? 1);
  return h2('span', { class: ['dashboard-rank__cell', index <= 3 ? 'dashboard-rank__cell--top' : ''] }, String(index));
}

const rankColumns = computed<PrimaryTableCol[]>(() => [
  { align: 'center', colKey: 'rankIndex', title: t('dashboard.rank'), width: 80, cell: (_h, { row }) => rankCell(h, row as Record<string, unknown>) },
  { align: 'left', ellipsis: true, colKey: 'name', title: t('dashboard.topClients'), minWidth: 160 },
  { align: 'center', colKey: 'count', title: t('dashboard.count'), width: 90 }
]);

const rankData = computed(() =>
  topStats.value.top_clients.map((item, index) => ({ rankIndex: index + 1, name: item.name, count: item.count }))
);

const domainColumns = computed<PrimaryTableCol[]>(() => [
  { align: 'center', colKey: 'rankIndex', title: t('dashboard.rank'), width: 80, cell: (_h, { row }) => rankCell(h, row as Record<string, unknown>) },
  { align: 'left', ellipsis: true, colKey: 'name', title: t('dashboard.topDomains'), minWidth: 160 },
  { align: 'center', colKey: 'count', title: t('dashboard.count'), width: 90 }
]);

const domainData = computed(() =>
  topStats.value.top_domains.map((item, index) => ({ rankIndex: index + 1, name: item.name, count: item.count }))
);

function auditAction(value: string) {
  const key = `logs.audit.actionValues.${value.toLowerCase()}`;
  const out = t(key);
  return out === key ? value : out;
}
const eventColumns = computed<PrimaryTableCol[]>(() => [
  { colKey: 'username', title: t('logs.audit.user'), width: 110 },
  { colKey: 'action', title: t('logs.audit.action'), width: 130, cell: (_h, { row }) => auditAction(String(row.action)) },
  { colKey: 'resource_type', title: t('logs.audit.resource'), width: 130 },
  {
    colKey: 'created_at',
    title: t('common.createdAt'),
    width: 170,
    cell: (_h, { row }) => {
      const value = String((row as { created_at?: string }).created_at ?? '');
      const date = new Date(value);
      return Number.isNaN(date.getTime())
        ? value
        : date.toLocaleString(locale.value, { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false });
    }
  }
]);

const recentEvents = ref<AuditLog[]>([]);

const permission = usePermission();
const showStats = computed(() => permission.canRead('settings'));
const showAudit = computed(() => permission.canRead('audit'));
async function loadAll() {
  dashboardError.value = '';
  auditError.value = '';
  chartReady.value = false;

  const [dashboardResult, auditResult] = await Promise.allSettled([
    showStats.value ? getDashboardStats() : null,
    showAudit.value ? listAuditLogs({ page: 1, page_size: 10 }) : null,
    showStats.value && loadTop(),
    showStats.value && loadLongTermStats(), showStats.value && loadPending()
  ]);

  if (dashboardResult.status === 'fulfilled' && dashboardResult.value) {
    const d = dashboardResult.value;
    summary.value=d;
    stats.value.dnsQueries = d.dns_queries_today;
    stats.value.cacheHitRate = Math.round(d.cache_hit_rate);
    stats.value.activeLeases = d.active_leases;
    stats.value.ipamUsage = Math.round(d.ipam_usage*10)/10;

    const hourlyData = d.recent_dns_stats as HourlyDNSStats[];
    if (hourlyData && hourlyData.length > 0) {
      const hours = hourlyData.map(item => {
        const parts = item.hour.split(' ');
        const timePart = parts[1] ?? item.hour;
        return timePart.substring(0, 5);
      });
      chartData.value = { hours, queries: hourlyData.map(item => item.queries) };
    }
  } else if (dashboardResult.status === 'rejected') {
    dashboardError.value = errorText(dashboardResult.reason);
  }

  if (auditResult.status === 'fulfilled' && auditResult.value) {
    recentEvents.value = auditResult.value.data;
  } else if (auditResult.status === 'rejected') {
    auditError.value = errorText(auditResult.reason);
  }
  chartReady.value = true;
}

onMounted(loadAll);
</script>

<template>
  <div class="td-page dashboard-base">
    <div class="overview-head">
      <h1 class="overview-title">{{ t('route.dashboard') }}</h1>
      <nav class="shortcuts" :aria-label="t('route.dashboard')">
        <RouterLink v-if="permission.canRead('ipam')" to="/ipam/addresses">{{ t('ddi.ipamShortcut') }}</RouterLink>
        <RouterLink v-if="permission.canRead('dhcp')" to="/dhcp/leases">{{ t('ddi.dhcpShortcut') }}</RouterLink>
        <RouterLink v-if="permission.canRead('dns')" :to="{path:'/logs/dns', query:recentLogWindow()}">{{ t('ddi.dnsShortcut') }}</RouterLink>
      </nav>
    </div>
    <ConfigReplicationAlert v-if="showStats" />
    <TAlert
      v-if="dashboardError || topError || statsError || auditError"
      theme="error"
      role="alert"
      class="dashboard-error"
      :message="dashboardError || topError || statsError || auditError"
    >
      <template #operation>
        <TButton size="small" theme="primary" variant="outline" @click="loadAll">{{ t('common.retry') }}</TButton>
      </template>
    </TAlert>


    <TRow v-if="showStats" :gutter="[16, 16]" class="row-container">
      <TCol v-if="permission.canRead('dns')" :xs="6" :xl="3">
        <TCard :title="t('dashboard.dnsQueriesToday')" :bordered="false" class="dashboard-item dashboard-item--main-color">
          <div class="dashboard-item-top"><span>{{ stats.dnsQueries.toLocaleString('en-US') }}</span></div>
          <div class="dashboard-item-left"><span v-if="!chartData.queries.some(Boolean)" class="dashboard-item-icon"><TIcon name="internet" /></span><DashboardSparkline v-else :values="chartData.queries" type="line" /></div>
          <template v-if="dnsTrend" #footer>
            <div class="dashboard-item-bottom">
              <div class="dashboard-item-block">
                <span>{{ t('dashboard.trend') }}</span>
                <DashboardTrend :value="dnsTrend" />
              </div>
            </div>
          </template>
          <RouterLink class="metric-link" to="/logs/dns" :aria-label="t('dashboard.dnsQueriesToday')"></RouterLink>
        </TCard>
      </TCol>
      <TCol v-if="permission.canRead('dns')" :xs="6" :xl="3">
        <TCard :title="t('dashboard.cacheHitRate')" :bordered="false" class="dashboard-item">
          <div class="dashboard-item-top"><span>{{ stats.cacheHitRate }}%</span></div>
          <div class="dashboard-item-left"><span v-if="!cacheSeries.some(Boolean)" class="dashboard-item-icon"><TIcon name="chart-pie" /></span><DashboardSparkline v-else :values="cacheSeries" type="bar" /></div>
          <template v-if="cacheTrend" #footer>
            <div class="dashboard-item-bottom">
              <div class="dashboard-item-block">
                <span>{{ t('dashboard.trend') }}</span>
                <DashboardTrend :value="cacheTrend" />
              </div>
            </div>
          </template>
          <RouterLink class="metric-link" to="/dns/cache" :aria-label="t('dashboard.cacheHitRate')"></RouterLink>
        </TCard>
      </TCol>
      <TCol v-if="permission.canRead('dhcp')" :xs="6" :xl="3">
        <TCard :title="t('dashboard.activeLeases')" :bordered="false" class="dashboard-item">
          <div class="dashboard-item-top"><span>{{ summary?.leases_known?stats.activeLeases.toLocaleString(locale):'—' }}</span></div>
          <div class="dashboard-item-left"><span class="dashboard-item-icon"><TIcon name="desktop" /></span></div>
          <RouterLink class="metric-link" to="/dhcp/leases?status=active" :aria-label="t('dashboard.activeLeases')"></RouterLink>
        </TCard>
      </TCol>
      <TCol v-if="permission.canRead('ipam')" :xs="6" :xl="3">
        <TCard :title="t('ddi.usedV4')" :bordered="false" class="dashboard-item">
          <div class="dashboard-item-top"><span>{{ capacity?.ipv4.total ? stats.ipamUsage+'%' : '—' }}</span></div>
          <div class="dashboard-item-left"><span class="dashboard-item-icon"><TIcon name="layers" /></span></div>
          <RouterLink class="metric-link" to="/ipam/addresses" :aria-label="t('dashboard.ipamUsage')"></RouterLink>
        </TCard>
      </TCol>
    </TRow>

    <section v-if="showStats" class="capacity-strip">
      <div v-if="permission.canRead('ipam')" class="capacity-main">
        <div class="capacity-title">
          <RouterLink to="/ipam/subnets">{{ t('ddi.capacity') }}</RouterLink>
          <span v-if="capacity">{{ t('ddi.allocated') }} {{ capacity.assigned }} / {{ capacity.ipv4.total }}</span>
        </div>
        <template v-if="capacity">
          <div class="capacity-list">
            <RouterLink :to="{path:'/ipam/addresses',query:{status:'available'}}">{{ t('ddi.available') }} <b>{{ capacity.ipv4.available }}</b></RouterLink>
            <RouterLink :to="{path:'/ipam/addresses',query:{status:'reserved'}}">{{ t('ipam.addresses.statusReserved') }} <b>{{ capacity.ipv4.reserved }}</b></RouterLink>
            <RouterLink :to="{path:'/ipam/addresses',query:{status:'conflict'}}" :class="{risk:capacity.ipv4.conflict>0}">{{ t('ddi.ipConflict') }} <b>{{ capacity.ipv4.conflict }}</b></RouterLink>
          </div>
          <details class="by-status">
            <summary>{{ t('ddi.statusHelp') }}</summary>
            <div class="capacity-list">
              <RouterLink v-for="item in statusDetails" :key="item.status" :to="{path:'/ipam/addresses',query:{status:item.status}}">{{ item.label }} {{ item.count }}</RouterLink>
            </div>
            <p v-if="capacity.ipv6_prefixes">{{ t('ddi.prefixes') }} {{ capacity.ipv6_prefixes }} · {{ t('ddi.occupied') }} {{ capacity.ipv6_occupied }} / {{ capacity.ipv6_total }}</p>
          </details>
        </template>
        <span v-else>{{ t('ddi.unavailable') }}</span>
      </div>
      <div v-if="permission.canRead('dhcp')" class="capacity-main">
        <div class="capacity-title"><RouterLink to="/dhcp/scopes">{{ t('ddi.minFree') }}</RouterLink></div>
        <template v-if="low">
          <div class="capacity-list">
            <RouterLink :to="{path:'/logs/dhcp',query:{scope_id:low.id,...recentLogWindow()}}">{{ low.name }}</RouterLink>
            <span :class="{risk: low.available<3}">{{ t('ddi.poolCount') }} <b>{{ low.available }} / {{ low.total }}</b></span>
          </div>
        </template>
        <span v-else>{{ summary?.pools_known?t('ddi.noPool'):t('ddi.unavailable') }}</span>
        <RouterLink class="by-status" to="/settings/dataplane">{{ t('ddi.pending') }} {{ pending??'—' }}</RouterLink>
      </div>
    </section>
    <!-- MiddleChart: full-width DNS analytics card. -->
    <TCard v-if="showStats" :bordered="false" class="dashboard-chart-card row-container">
      <template #title>
        <div class="card-title-row">
          <span>{{ t('dashboard.dnsStats') }}</span>
          <TSelect v-model="statsRange" :options="statsRangeOptions" size="small" style="width: 130px" @change="loadLongTermStats" />
        </div>
      </template>
      <TLoading :loading="!chartReady" size="small">
        <StatsTrendChart v-if="chartReady" :stats="ltStats" />
      </TLoading>
    </TCard>

    <!-- RankList: two side-by-side ranking tables. -->
    <TRow v-if="showStats" :gutter="[16, 16]" class="row-container">
      <TCol :xs="12" :xl="6">
        <TCard :title="t('dashboard.topClients')" :bordered="false" class="dashboard-rank-card">
          <template #actions>
            <TRadioGroup v-model="topRange" :options="topRangeOptions" size="small" variant="default-filled" @change="loadTop" />
          </template>
          <TTable :columns="rankColumns" :data="rankData" row-key="name" size="small" />
        </TCard>
      </TCol>
      <TCol :xs="12" :xl="6">
        <TCard :title="t('dashboard.topDomains')" :bordered="false" class="dashboard-rank-card">
          <template #actions>
            <TRadioGroup v-model="topRange" :options="topRangeOptions" size="small" variant="default-filled" @change="loadTop" />
          </template>
          <TTable :columns="domainColumns" :data="domainData" row-key="name" size="small" />
        </TCard>
      </TCol>
    </TRow>

    <!-- OutputOverview: wide DNS trend + response-code / blocked summary panel. -->
    <TRow v-if="showStats" :gutter="[16, 16]" class="row-container">
      <TCol :xs="12" :xl="9">
        <TCard :bordered="false" :title="t('dashboard.dnsQueryTrend')" class="dashboard-overview-card overview-panel">
          <TLoading :loading="!chartReady" size="small">
            <DashboardChart v-if="chartReady" :hours="chartData.hours" :queries="chartData.queries" />
          </TLoading>
        </TCard>
      </TCol>
      <TCol :xs="12" :xl="3">
        <TCard :bordered="false" class="dashboard-overview-card export-panel">
          <template #actions>
            <TButton size="small" @click="loadTop">{{ t('common.refresh') }}</TButton>
          </template>
          <div class="export-tiles">
            <div class="export-tile">
              <span class="export-tile__label">{{ t('dashboard.rcodeNoError') }}</span>
              <span class="export-tile__value">{{ topStats.rcodes.noerror }}</span>
              <span class="export-tile__meta">{{ t('dashboard.statsTotal') }} {{ topStats.rcodes.total }}</span>
            </div>
            <div class="export-tile">
              <span class="export-tile__label">{{ t('dashboard.topBlocked') }}</span>
              <span class="export-tile__value">{{ topStats.top_blocked.length }}</span>
              <span class="export-tile__meta">{{ t('dashboard.statsBlocked') }} {{ topStats.rcodes.nxdomain }}</span>
            </div>
          </div>
          <ul class="rcode-list">
            <li v-for="(value, key) in topStats.rcodes" :key="key" class="rcode-row">
              <span class="rcode-label">{{ rcodeLabel(String(key)) }}</span>
              <span class="rcode-value">{{ value }}</span>
            </li>
          </ul>
        </TCard>
      </TCol>
    </TRow>

    <TCard v-if="showAudit" :bordered="false" class="dashboard-rank-card" :title="t('dashboard.recentEvents')">
      <TTable :columns="eventColumns" :data="recentEvents" row-key="created_at" size="small" stripe hover />
    </TCard>
  </div>
</template>

<style scoped>
.overview-title { margin: 0; font-size: 26px; line-height: 1.4; letter-spacing: -.6px; font-weight: 650; }
.dashboard-item-left :deep(.sparkline) { width: clamp(46px,6vw,100px); height: 36px; }
@media (max-width: 600px) {
  .dashboard-base .dashboard-item { padding: 12px; }
  .dashboard-base .dashboard-item-top > span { font-size: 24px; }
  .dashboard-item-left { display: none; }
  .dashboard-base .dashboard-chart-card { padding: 14px; }
}

.dashboard-base { display: flex; flex-direction: column; gap: 16px; }
.dashboard-error { margin-bottom: 8px; }
.overview-head,.shortcuts,.capacity-title,.capacity-list{display:flex;align-items:center;gap:8px 18px;flex-wrap:wrap}
.overview-head,.capacity-title{justify-content:space-between}
.shortcuts a,.capacity-title a,.capacity-list a,.by-status{color:var(--td-brand-color);text-decoration:none}
.capacity-strip{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(340px,100%),1fr));gap:16px;width:100%}
.capacity-main{background:var(--td-bg-color-container);border:1px solid var(--td-component-border);padding:16px 20px;border-radius:var(--td-radius-large);min-width:0;overflow-wrap:anywhere}
.capacity-title a{color:var(--td-text-color-primary);font-weight:600;font-size:16px}
.capacity-list{margin:10px 0}
.capacity-list a{color:var(--td-text-color-secondary)}
.capacity-list b{color:var(--td-text-color-primary);font-variant-numeric:tabular-nums}
.capacity-list .risk,.capacity-list .risk b{color:var(--td-error-color)}
.by-status{display:block;font-size:13px;margin-top:8px;cursor:pointer}
.capacity-list a:hover,.shortcuts a:hover,.capacity-title a:hover,.by-status:hover{text-decoration:underline}
.dashboard-item{position:relative}
.metric-link{position:absolute;inset:0;border-radius:inherit;z-index:1}
.metric-link:focus-visible,.metric-link:hover{outline:2px solid var(--td-brand-color);outline-offset:-2px}
.row-container { width: 100%; }

/* TRow gutters inset every col 8px per side, so gutter rows end 8px short of
   the full-width chart card below. Compensate the row box; the view-scoped
   width:100% rule would otherwise keep the right edge 8px short. Scoped to
   TRow only — the chart card is also .row-container and must stay flush. */
.t-row.row-container {
  width: calc(100% + 16px);
  margin-left: -8px;
  margin-right: -8px;
}
.dashboard-item { padding: var(--td-comp-paddingTB-l) var(--td-comp-paddingLR-l); height: 100%; }
.dashboard-item :deep(.t-card__header), .dashboard-item :deep(.t-card__footer) { padding: 0; }
.dashboard-item :deep(.t-card__title) { font: var(--td-font-body-medium); color: var(--td-text-color-secondary); }
.dashboard-item :deep(.t-card__body) {
  display: flex; flex-direction: column; justify-content: space-between; flex: 1; position: relative;
  padding: 0; margin-top: 12px;
}
.dashboard-item-top { display: flex; align-items: flex-start; }
.dashboard-item-top > span { font-size: 32px; font-weight: 600; line-height: 1.2; font-variant-numeric: tabular-nums; color: var(--td-text-color-primary); }
.dashboard-item-bottom { display: flex; align-items: center; justify-content: space-between; }
.dashboard-item-bottom > .t-icon { font-size: var(--td-comp-size-xxxs); cursor: pointer; }
.dashboard-item-block { display: flex; align-items: center; gap: var(--td-comp-margin-s); color: var(--td-text-color-placeholder); }
.dashboard-item-left { position: absolute; top: 0; right: 0; }
.dashboard-item-icon {
  display: inline-flex; align-items: center; justify-content: center;
  width: 36px; height: 36px;
  border-radius: 11px; background: var(--td-brand-color-light); color: var(--td-brand-color); font-size: 20px;
}
/* The KPI row reads better as four equal cards; hierarchy comes from the
   value color instead of a solid brand block (user feedback: the solid blue
   card looked inconsistent with the other three). */
.dashboard-item--main-color { background: var(--td-bg-color-container); color: var(--td-text-color-primary); }
.dashboard-item--main-color :deep(.t-card__title) { color: var(--td-text-color-secondary); }
.dashboard-item--main-color .dashboard-item-top > span { color: var(--td-brand-color); }
.dashboard-item--main-color .dashboard-item-bottom { color: var(--td-text-color-placeholder); }

.dashboard-chart-card, .dashboard-rank-card, .dashboard-overview-card {
  padding: var(--td-comp-paddingTB-l) var(--td-comp-paddingLR-l);
}
.dashboard-chart-card :deep(.t-card__header), .dashboard-rank-card :deep(.t-card__header), .dashboard-overview-card :deep(.t-card__header) { padding: 0; }
.dashboard-chart-card :deep(.t-card__title), .dashboard-rank-card :deep(.t-card__title), .dashboard-overview-card :deep(.t-card__title) {
  font-size: 17px; font-weight: 600; line-height: 26px;
}
.dashboard-chart-card :deep(.t-card__body), .dashboard-rank-card :deep(.t-card__body), .dashboard-overview-card :deep(.t-card__body) {
  padding: 0; margin-top: var(--td-comp-margin-l);
}
.card-title-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; width: 100%; }
.dashboard-rank__cell {
  display: inline-flex; align-items: center; justify-content: center;
  width: 24px; height: 24px; border-radius: 50%; font-size: 14px; font-weight: 700;
  color: #fff; background-color: var(--td-gray-color-5);
}
.dashboard-rank__cell--top { background: var(--td-brand-color); }
.overview-panel :deep(.t-card__body) { padding: 0; }
.export-panel { display: flex; flex-direction: column; }
.export-panel :deep(.t-card__body) { margin-top: var(--td-comp-margin-s); }
/* Output overview right rail: two labelled tiles over a tidy response-code
   breakdown. Everything runs on TDesign tokens so dark mode follows. */
.export-tiles {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--td-comp-margin-s);
  margin-top: var(--td-comp-margin-s);
}
.export-tile {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xxs);
  min-width: 0;
  padding: var(--td-comp-paddingTB-s) var(--td-comp-paddingLR-s);
  background: var(--td-bg-color-secondarycontainer);
  border-radius: var(--td-radius-medium);
}
.export-tile__label { font: var(--td-font-body-small); color: var(--td-text-color-secondary); }
.export-tile__value { font-size: 32px; font-weight: 600; line-height: 1.2; font-variant-numeric: tabular-nums; color: var(--td-text-color-primary); }
.export-tile__meta {
  font: var(--td-font-body-small);
  color: var(--td-text-color-placeholder);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.rcode-list {
  list-style: none;
  margin: var(--td-comp-margin-l) 0 0;
  padding: 0;
}
.rcode-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--td-comp-margin-s);
  min-height: 34px;
  border-bottom: 1px solid var(--td-border-level-2-color);
  font: var(--td-font-body-medium);
}
.rcode-row:last-child { border-bottom: 0; }
.rcode-label { color: var(--td-text-color-secondary); }
.rcode-value { color: var(--td-text-color-primary); font-weight: 600; font-variant-numeric: tabular-nums; }
</style>