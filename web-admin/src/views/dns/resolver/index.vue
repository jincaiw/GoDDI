<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { MessagePlugin, Tag as TTag } from 'tdesign-vue-next';
import { getResolverSettings, type ResolverSettings } from '@/service/api/goddi/settings';

defineOptions({ name: 'DNSResolverPage' });

/**
 * Recursive resolver settings (UI49). The page reports what the server
 * actually serves: recursion on/off, DNSSEC validation in effect, the live
 * cache size and serve-stale. The ACL list is empty because this release does
 * not persist one, and the page says so instead of showing a fabricated list.
 */

const { t } = useI18n();
const settings = ref<ResolverSettings | null>(null);
const loading = ref(false);
const error = ref('');

const aclEmpty = computed(() => (settings.value?.allowedCidrs ?? []).length === 0);

async function load() {
  loading.value = true;
  error.value = '';
  try {
    settings.value = await getResolverSettings();
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('common.failed');
    void MessagePlugin.error(error.value);
  } finally {
    loading.value = false;
  }
}

onMounted(load);
</script>

<template>
  <div class="td-page">
    <TCard :bordered="false" class="td-page-header">
      <div>
        <h2>{{ t('dns.resolver.title') }}</h2>
        <p class="td-page-desc">{{ t('dns.resolver.description') }}</p>
      </div>
      <TButton variant="outline" :loading="loading" @click="load">{{ t('common.refresh') }}</TButton>
    </TCard>

    <TAlert v-if="error" theme="error" :message="error" class="td-page-alert" />

    <TCard :bordered="false" :loading="loading">
      <TDescriptions v-if="settings" :column="2" bordered size="medium">
        <TDescriptionsItem :label="t('dns.resolver.enabled')">
          <TTag :theme="settings.enabled ? 'success' : 'default'" variant="light">
            {{ settings.enabled ? t('common.enable') : t('common.disable') }}
          </TTag>
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('dns.resolver.dnssec')">
          <TTag :theme="settings.dnssecValidation ? 'success' : 'warning'" variant="light">
            {{ settings.dnssecValidation ? t('dns.resolver.dnssecOn') : t('dns.resolver.dnssecOff') }}
          </TTag>
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('dns.resolver.cacheEntries')">
          {{ settings.cacheEntries }}
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('dns.resolver.serveStale')">
          {{ settings.serveStale ? t('common.enable') : t('common.disable') }}
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('dns.resolver.allowedCidrs')" :span="2">
          <span v-if="aclEmpty" class="muted">{{ t('dns.resolver.aclNotPersisted') }}</span>
          <span v-else>{{ settings.allowedCidrs.join(', ') }}</span>
        </TDescriptionsItem>
        <TDescriptionsItem :label="t('dns.resolver.revision')" :span="2">
          {{ settings.revision }}
        </TDescriptionsItem>
      </TDescriptions>
      <TEmpty v-else-if="!loading && !error" :description="t('common.noData')" />
    </TCard>
  </div>
</template>

<style scoped>
.td-page { display: flex; flex-direction: column; gap: 16px; }
.td-page-header :deep(.t-card__body) {
  display: flex; align-items: center; justify-content: space-between; gap: 16px; padding: 16px 20px;
}
.td-page-desc { margin: 4px 0 0; color: var(--td-text-color-secondary); font-size: 13px; }
.muted { color: var(--td-text-color-secondary); }
</style>
