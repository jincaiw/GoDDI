<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { MessagePlugin, Tag as TTag } from 'tdesign-vue-next';
import { formatAPITime } from '@/utils/datetime';
import {
  getClusterNodes,
  getClusterStatus,
  type ClusterHaStatus,
  type ClusterNode,
} from '@/service/api/goddi/ha';

defineOptions({ name: 'ClusterStatusPage' });

/**
 * Cluster operations (UI32). The page reports the status the node actually
 * serves: its role, its watermark cursor and — when paired — the peer's.
 *
 * The node inventory is served by GET /api/v2/cluster/nodes and rendered below.
 * An empty list means no node is registered, which is a deployment fact; the
 * risk ranges and fence evidence remain unavailable and the page still says so
 * rather than rendering an empty table that would claim the pair has none.
 */

const { t } = useI18n();
const status = ref<ClusterHaStatus | null>(null);
const nodes = ref<ClusterNode[] | null>(null);
const loadingStatus = ref(false);
const loadingNodes = ref(false);
const loading = computed(() => loadingStatus.value || loadingNodes.value);
const error = ref('');

// An unknown enum value must fall back to the raw value, never a raw i18n key.
function label(prefix: string, value: string): string {
  const key = `${prefix}.${value}`;
  const localized = t(key);
  return localized === key ? value : localized;
}

const isSolo = computed(() => status.value?.role === 'solo');

// The status response already contains both cursors. Keep inventory failures
// independent so the operator can still see the current role and watermarks.
async function loadStatus() {
  loadingStatus.value = true;
  error.value = '';
  status.value = null;
  try {
    status.value = await getClusterStatus();
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('common.failed');
    void MessagePlugin.error(error.value);
  } finally {
    loadingStatus.value = false;
  }
}

async function loadNodes() {
  loadingNodes.value = true;
  nodes.value = null;
  try {
    const { items } = await getClusterNodes();
    if (Array.isArray(items)) nodes.value = items;
  } catch {
    // Only a successful, empty array means there are no registered nodes.
    nodes.value = null;
  } finally {
    loadingNodes.value = false;
  }
}

async function load() {
  if (loading.value) return;
  await Promise.all([loadStatus(), loadNodes()]);
}

function peerCursor(role: 'lease' | 'facts') {
  const p = status.value?.peer;
  if (!p) return t('cluster.status.noPeer');
  return role === 'lease' ? `${p.leaseSeq} · ${String(p.leaseHash ?? '').slice(0, 12)}…` : `${p.factsSeq} · ${String(p.factsHash ?? '').slice(0, 12)}…`;
}

onMounted(load);
</script>

<template>
  <div class="td-page">
    <TCard :bordered="false" class="td-page-header">
      <div>
        <h2>{{ t('cluster.status.title') }}</h2>
        <p class="td-page-desc">{{ t('cluster.status.description') }}</p>
      </div>
      <TButton variant="outline" :loading="loading" @click="load">{{ t('common.refresh') }}</TButton>
    </TCard>

    <TAlert v-if="error" theme="error" :message="error" class="td-page-alert" />

    <TCard :bordered="false" :loading="loadingStatus">
      <TDescriptions v-if="status" :column="2" bordered size="medium">
        <TDescriptionsItem :label="t('cluster.status.role')">
          <TTag :theme="isSolo ? 'default' : 'success'" variant="light">{{ label('cluster.status.roles', status.role) }}</TTag>
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.state')">
          <TTag :theme="status.state === 'healthy' ? 'success' : 'warning'" variant="light">
            {{ label('cluster.status.states', status.state) }}
          </TTag>
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.epoch')">{{ status.epoch }}</TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.canBind')">
          <TTag :theme="status.canBind ? 'success' : 'danger'" variant="light">
            {{ status.canBind ? t('cluster.status.canBindYes') : t('cluster.status.canBindNo') }}
          </TTag>
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.localLease')">
          {{ status.local.leaseSeq }} · {{ status.local.leaseHash.slice(0, 12) }}…
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.localFacts')">
          {{ status.local.factsSeq }} · {{ status.local.factsHash.slice(0, 12) }}…
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.peerLease')">
          {{ peerCursor('lease') }}
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.peerFacts')">
          {{ peerCursor('facts') }}
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.fenceState')">
          {{ label('cluster.status.fences', status.fenceState) }}
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.configState')">
          {{ label('cluster.status.configs', status.configState) }}
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('cluster.status.observedAt')" :span="2">
          {{ formatAPITime(status.observedAt) }}
        </TDescriptionsItem>
      </TDescriptions>
      <TEmpty v-else-if="!loadingStatus && !error" :description="t('common.noData')" />
    </TCard>

    <TCard :bordered="false" :loading="loadingNodes" :aria-busy="loadingNodes">
      <h3 class="td-section-title">{{ t('cluster.nodes.title') }}</h3>
      <p class="td-page-desc">{{ t('cluster.nodes.description') }}</p>
      <TAlert
        v-if="!loadingNodes && nodes === null"
        theme="error"
        :message="t('cluster.nodes.unavailable')"
        class="td-page-alert"
        role="alert"
      />
      <TTable
        v-else-if="nodes?.length"
        row-key="id"
        :data="nodes"
        :columns="[
          { colKey: 'role', title: t('cluster.nodes.role') },
          { colKey: 'address', title: t('cluster.nodes.address') },
          { colKey: 'id', title: t('cluster.nodes.id') },
          { colKey: 'certificateFingerprint', title: t('cluster.nodes.fingerprint') },
        ]"
      >
        <template #role="{ row }">{{ label('cluster.status.roles', row.role) }}</template>
        <template #certificateFingerprint="{ row }">
          {{ row.certificateFingerprint || t('cluster.nodes.noFingerprint') }}
        </template>
      </TTable>
      <TEmpty v-else-if="nodes?.length === 0" :description="t('cluster.nodes.empty')" />
    </TCard>

    <TCard :bordered="false">
      <TAlert theme="warning">{{ t('cluster.status.inventoryUnavailable') }}</TAlert>
    </TCard>
  </div>
</template>

<style scoped>
.td-page { display: flex; flex-direction: column; gap: 16px; }
.td-page-header :deep(.t-card__body) {
  display: flex; align-items: center; justify-content: space-between; gap: 16px; padding: 16px 20px;
}
.td-page-desc { margin: 4px 0 0; color: var(--td-text-color-secondary); font-size: 13px; }
.td-section-title { margin: 0 0 4px; font-size: 15px; font-weight: 600; }
</style>
