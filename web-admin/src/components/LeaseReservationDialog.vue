<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { ApiError } from '@/service/api/goddi/client';
import { type DHCPLease, leasePromotion, type LeasePromotion } from '@/service/api/goddi/dhcp';
import { formatAPITime } from '@/utils/datetime';
import { usePermission } from '@/composables/usePermission';

const item = defineModel<DHCPLease | null>('lease', { required:true });
const { t } = useI18n();
const perm = usePermission();
const loading = ref(false);
const failure = ref('');
const preview = ref<LeasePromotion>();
const showDNS = ref(false);
const lease = computed(() => preview.value?.lease);
const host = computed(() => {
  const name = lease.value?.hostname?.trim().replace(/\.$/, '') ?? '';
  if (!name || !/^[\w.-]+$/.test(name)) return '';
  if (name.includes('.')) return name;
  return preview.value?.domain ? name + '.' + preview.value.domain.replace(/\.$/, '') : '';
});
const ptr = computed(() => lease.value ? lease.value.ip_address.split('.').reverse().join('.') + '.in-addr.arpa.' : '');
let seq = 0;
async function check(apply = false) {
  const current = ++seq;
  const original = item.value;
  if (!original || loading.value || !perm.canWrite('dhcp')) return;
  const digest = apply ? preview.value?.digest : undefined;
  if (apply && (!digest || preview.value?.state !== 'ready')) return;
  loading.value = true;
  failure.value = '';
  try {
    const data = await leasePromotion(original.id, digest);
    if (current !== seq) return;
    if (data.lease.ip_address !== original.ip_address || data.lease.scope_id !== original.scope_id ||
        data.lease.mac_address !== original.mac_address || data.lease.client_id !== original.client_id ||
        data.lease.generation !== original.generation) {
      preview.value = undefined;
      failure.value = t('ddi.leaseChanged');
    } else preview.value = data;
  } catch (err) {
    if (current !== seq) return;
    preview.value = undefined;
    const status = err instanceof ApiError ? err.status : 0;
    failure.value = t(status === 503 ? 'ddi.needOwner' : status === 409 ? 'ddi.leaseChanged' : 'common.failed');
  } finally {
    if (current === seq) loading.value = false;
  }
}
watch(item, value => {
  seq++;
  loading.value = false;
  failure.value = '';
  preview.value = undefined;
  showDNS.value = false;
  if (value) void check();
});
</script>

<template>
  <TDialog
    v-if="item"
    :visible="Boolean(item)" :header="t('ddi.planLease')" width="min(560px, 96vw)" :close-on-overlay-click="!loading"
    @close="item = null"
  >
    <TLoading :loading="loading">
      <TAlert v-if="failure" theme="error" :message="failure" />
      <template v-if="preview && lease">
        <TDescriptions :column="1" size="small" bordered>
          <TDescriptionsItem :label="t('dhcp.leases.scope')">{{ lease.scope_name }} · {{ lease.scope_id }}</TDescriptionsItem>
          <TDescriptionsItem :label="t('dhcp.leases.ip')">{{ lease.ip_address }}</TDescriptionsItem>
          <TDescriptionsItem :label="t('dhcp.leases.mac')">{{ lease.mac_address }}</TDescriptionsItem>
          <TDescriptionsItem :label="t('ddi.clientId')">{{ lease.client_id || '—' }}</TDescriptionsItem>
          <TDescriptionsItem :label="t('dhcp.leases.endTime')">{{ formatAPITime(lease.lease_end) }}</TDescriptionsItem>
        </TDescriptions>
        <TAlert v-if="preview.state === 'conflict'" theme="warning" :message="t('ddi.bindingConflict')" />
        <TAlert
          v-else-if="preview.state !== 'ready'" :theme="preview.state === 'applied' ? 'success' : 'info'"
          :message="t(preview.state === 'applied' ? 'ddi.applied' : 'ddi.submitted') + ' · ' + preview.reservation_id"
        />
        <p v-else>{{ t('ddi.keepLease') }}</p>
        <template v-if="host && perm.canRead('dns')">
          <TCheckbox v-model="showDNS">{{ t('ddi.dnsPreview') }}</TCheckbox>
          <div v-if="showDNS" class="dns">
            <code>{{ host }}. A {{ lease.ip_address }}</code>
            <code>{{ ptr }} PTR {{ host }}.</code>
            {{ t('ddi.dnsSeparate') }}
          </div>
        </template>
        <p v-else>{{ t('ddi.noDnsAction') }}</p>
      </template>
    </TLoading>
    <template #footer>
      <TButton variant="text" @click="item = null">{{ t('common.close') }}</TButton>
      <TButton v-if="preview?.state === 'ready'" :loading="loading" @click="check(true)">{{ t('ddi.reservationOnly') }}</TButton>
      <TButton v-else-if="preview?.state !== 'applied'" :loading="loading" @click="check()">{{ t('ddi.recheck') }}</TButton>
    </template>
  </TDialog>
</template>

<style scoped>
.dns { display: grid; gap: 6px; margin-top: 12px; overflow-wrap: anywhere; }
:deep(.t-alert) { margin: 12px 0; }
</style>
