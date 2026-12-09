<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { MessagePlugin, Tag as TTag } from 'tdesign-vue-next';
import { usePermission } from '@/composables/usePermission';
import { formatAPITime } from '@/utils/datetime';
import {
  getLicenseStatus,
  installLicense,
  type LicenseStatus
} from '@/service/api/goddi/settings';

defineOptions({ name: 'SystemLicensePage' });

/**
 * Licence status and installation (UI40). The page reports what the server
 * verified: enforcement state, the licence status, whether writes are allowed
 * and why not. It never decides those facts itself, and it never shows a
 * status the API did not report.
 */

const { t } = useI18n();
const perm = usePermission();

const status = ref<LicenseStatus | null>(null);
const loading = ref(false);
const installing = ref(false);
const error = ref('');
const document = ref('');
const showInstall = ref(false);

const canWrite = computed(() => perm.canWrite('settings'));

// An unknown status must not render a raw i18n key; fall back to the raw value.
function statusLabel(value: string | undefined): string {
  const key = `settings.license.statusValues.${String(value ?? '')}`;
  const localized = t(key);
  return localized === key ? String(value ?? '-') : localized;
}

function statusTheme(value: string | undefined): 'success' | 'warning' | 'danger' | 'default' {
  if (value === 'valid') return 'success';
  if (value === 'grace' || value === 'unlicensed') return 'warning';
  if (value === 'expired' || value === 'invalid') return 'danger';
  return 'default';
}

async function load() {
  loading.value = true;
  error.value = '';
  try {
    status.value = await getLicenseStatus();
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('common.failed');
    void MessagePlugin.error(error.value);
  } finally {
    loading.value = false;
  }
}

async function submit() {
  if (!canWrite.value) return;
  installing.value = true;
  try {
    await installLicense(document.value);
    void MessagePlugin.success(t('settings.license.installSuccess'));
    showInstall.value = false;
    document.value = '';
    await load();
  } catch (err) {
    void MessagePlugin.error(err instanceof Error ? err.message : t('common.failed'));
  } finally {
    installing.value = false;
  }
}

onMounted(load);
</script>

<template>
  <div class="td-page">
    <TCard :bordered="false" class="td-page-header">
      <div class="td-page-title">
        <h2>{{ t('settings.license.title') }}</h2>
        <p class="td-page-desc">{{ t('settings.license.description') }}</p>
      </div>
      <TSpace>
        <TButton variant="outline" :loading="loading" @click="load">
          {{ t('common.refresh') }}
        </TButton>
        <TButton v-if="canWrite" theme="primary" @click="showInstall = true">
          {{ t('settings.license.install') }}
        </TButton>
      </TSpace>
    </TCard>

    <TAlert v-if="error" theme="error" :message="error" class="td-page-alert" />

    <TLoading :loading="loading" size="small">
      <TCard v-if="status" :bordered="false">
        <TDescriptions :column="2" bordered size="small">
          <TDescriptionsItem :label="t('settings.license.enforcement')">
            <TTag :theme="status.enforcement === 'enabled' ? 'success' : 'default'" variant="light">
              {{ status.enforcement === 'enabled' ? t('settings.license.enabled') : t('settings.license.disabled') }}
            </TTag>
          </TDescriptionsItem>
          <TDescriptionsItem :label="t('settings.license.status')">
            <TTag :theme="statusTheme(status.status)" variant="light">{{ statusLabel(status.status) }}</TTag>
          </TDescriptionsItem>
          <TDescriptionsItem :label="t('settings.license.edition')">
            {{ status.edition || '-' }}
          </TDescriptionsItem>
          <TDescriptionsItem :label="t('settings.license.expiresAt')">
            {{ formatAPITime(status.expires_at) }}
          </TDescriptionsItem>
          <TDescriptionsItem :label="t('settings.license.boundNodes')">
            {{ status.bound_nodes ?? '-' }}
          </TDescriptionsItem>
          <TDescriptionsItem :label="t('settings.license.writes')">
            <TTag :theme="status.allow_writes ? 'success' : 'danger'" variant="light">
              {{ status.allow_writes ? t('settings.license.writesAllowed') : t('settings.license.writesRefused') }}
            </TTag>
          </TDescriptionsItem>
        </TDescriptions>
        <TAlert v-if="status.reason" theme="warning" :message="status.reason" class="license-reason" />
      </TCard>
      <TCard v-else-if="!loading" :bordered="false">
        <TEmpty :description="t('common.noData')" />
      </TCard>
    </TLoading>

    <TDialog
      v-model:visible="showInstall"
      :header="t('settings.license.install')"
      :confirm-btn="{ loading: installing, content: t('common.save') }"
      :cancel-btn="t('common.cancel')"
      width="640px"
      @confirm="submit"
    >
      <p class="install-hint">{{ t('settings.license.installHint') }}</p>
      <TTextarea v-model="document" :autosize="{ minRows: 8, maxRows: 14 }" :placeholder="t('settings.license.pasteDocument')" />
    </TDialog>
  </div>
</template>

<style scoped>
.td-page {
  display: flex;
  flex-direction: column;
  gap: 16px;
}
.td-page-header :deep(.t-card__body) {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 16px 20px;
}
.td-page-desc {
  margin: 4px 0 0;
  color: var(--td-text-color-secondary);
  font-size: 13px;
}
.license-reason {
  margin-top: 12px;
}
.install-hint {
  margin: 0 0 8px;
  color: var(--td-text-color-secondary);
  font-size: 13px;
}
</style>
