<script setup lang="ts">
import { onMounted, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { Tag as TTag } from 'tdesign-vue-next';
import { formatAPITime } from '@/utils/datetime';
import {
  getDataPlaneStatus,
  type DataPlaneLevel,
  type DataPlanePlane
} from '@/service/api/goddi/dataplane';

defineOptions({ name: 'SettingsDataPlanePage' });

const { t } = useI18n();

const loading = ref(true);
const error = ref('');
const status = ref<DataPlaneLevel>('ok');
const planes = ref<DataPlanePlane[]>([]);

// Queue names are whatever the data plane reports. The page renders those,
// not a hardcoded list, so a queue added on the server shows up here without a
// client change and a renamed one cannot silently disappear.
function pendingEntries(plane: DataPlanePlane): Array<[string, number]> {
  return Object.entries(plane.details?.pending ?? {}).sort(([a], [b]) => a.localeCompare(b));
}

function queueLabel(name: string): string {
  const key = `settings.dataPlane.pending.${name}`;
  const localized = t(key);
  return localized === key ? name : localized;
}

// A response without a status must never render a raw i18n key; fall back to
// an explicit unknown label instead.
function levelLabel(level: DataPlaneLevel | undefined): string {
  const key = `settings.dataPlane.levels.${String(level ?? '')}`;
  const localized = t(key);
  return localized === key ? t('settings.dataPlane.levels.unknown') : localized;
}

function levelTheme(level: DataPlaneLevel): 'success' | 'warning' | 'danger' {
  if (level === 'ok') return 'success';
  if (level === 'degraded') return 'warning';
  return 'danger';
}

// A plane is lagging when any fact queue still holds a row. Showing zero as
// "in sync" and anything else as "pending" is the whole point of this page:
// a committed row is not yet a served fact while the count is non-zero.
function totalPending(plane: DataPlanePlane): number {
  if (!plane.details) return 0;
  return Object.values(plane.details.pending ?? {}).reduce((sum, n) => sum + n, 0);
}

// A plane without details has no runner behind it. Rendering zeros for it
// would look like a healthy measurement of nothing, so the page says so.
function hasDetails(plane: DataPlanePlane): boolean {
  return !!plane.details;
}

async function load() {
  loading.value = true;
  error.value = '';
  try {
    const result = await getDataPlaneStatus();
    status.value = result.status;
    planes.value = result.planes ?? [];
  } catch (err: unknown) {
    error.value = err instanceof Error ? err.message : t('common.failed');
  } finally {
    loading.value = false;
  }
}

onMounted(load);
</script>

<template>
  <div class="td-page">
    <TCard :bordered="false" class="td-page-header">
      <h2>{{ t('settings.dataPlane.title') }}</h2>
      <p class="td-page-desc">{{ t('settings.dataPlane.description') }}</p>
    </TCard>

    <TAlert v-if="error" theme="error" :message="error" class="td-page-alert" />
    <TLoading :loading="loading" size="small">
      <div class="overall">
        <span>{{ t('settings.dataPlane.overall') }}</span>
        <TTag :theme="levelTheme(status)">{{ levelLabel(status) }}</TTag>
      </div>

      <div v-for="plane in planes" :key="plane.plane" class="plane-card">
        <div class="plane-head">
          <strong>{{ plane.plane }}</strong>
          <span class="pending-total">
            {{ t('settings.dataPlane.totalPending') }} {{ totalPending(plane) }}
          </span>
          <TTag :theme="levelTheme(plane.level)">
            {{ levelLabel(plane.level) }}
          </TTag>
        </div>
        <div v-if="plane.reasons?.length" class="reasons">
          <span v-for="reason in plane.reasons" :key="reason">{{ reason }}</span>
        </div>
        <p v-if="!hasDetails(plane)" class="empty">{{ t('settings.dataPlane.noDetails') }}</p>
        <div v-if="hasDetails(plane)" class="metrics">
          <div v-for="[name, count] in pendingEntries(plane)" :key="name" class="metric">
            <span class="metric-label">{{ queueLabel(name) }}</span>
            <span class="metric-value" :class="{ lagging: count > 0 }">{{ count }}</span>
          </div>
          <div class="metric">
            <span class="metric-label">{{ t('settings.dataPlane.heldLeases') }}</span>
            <span class="metric-value">{{ plane.details?.held_leases ?? 0 }}</span>
          </div>
          <div class="metric">
            <span class="metric-label">{{ t('settings.dataPlane.refusedRows') }}</span>
            <span class="metric-value" :class="{ lagging: (plane.details?.refused_rows ?? 0) > 0 }">
              {{ plane.details?.refused_rows ?? 0 }}
            </span>
          </div>
        </div>
        <div v-if="hasDetails(plane)" class="timestamps">
          <span>{{ t('settings.dataPlane.probedAt') }} {{ formatAPITime(plane.details?.probed_at) }}</span>
          <span>{{ t('settings.dataPlane.lastSuccess') }} {{ formatAPITime(plane.details?.last_success) }}</span>
        </div>
      </div>
      <p v-if="!planes.length && !loading" class="empty">{{ t('settings.dataPlane.empty') }}</p>
    </TLoading>
  </div>
</template>

<style scoped>
.overall { display: flex; align-items: center; gap: 12px; margin-bottom: 16px; }
.plane-card { border: 1px solid var(--td-border-level-1-color); border-radius: 8px; padding: 16px; margin-bottom: 12px; }
.plane-head { display: flex; align-items: center; gap: 12px; margin-bottom: 8px; }
.pending-total { color: var(--td-text-color-secondary); font-size: 13px; }
.reasons { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 12px; font-size: 13px; }
.metrics { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 8px 24px; }
.metric { display: flex; justify-content: flex-start; gap: 8px; align-items: baseline; }
.metric-label { color: var(--td-text-color-secondary); font-size: 13px; }
.metric-value { font-variant-numeric: tabular-nums; font-weight: 600; min-width: 2ch; }
.lagging { color: var(--td-warning-color-text, var(--td-warning-color)); }
.timestamps { display: flex; flex-wrap: wrap; gap: 16px; margin-top: 12px; font-size: 12px; color: var(--td-text-color-secondary); }
.empty { color: var(--td-text-color-secondary); }
</style>
