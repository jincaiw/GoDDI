<script setup lang="ts">
import ToolDrawer from '@/components/ToolDrawer.vue';
import { computed, ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { previewAccess, type AccessPreview } from '@/service/api/goddi/auth';
import type { User } from '@/service/api/goddi/user';

const user = defineModel<User | null>({ required: true });
const { t, te } = useI18n();
const current = ref<AccessPreview>();
const busy = ref(false);
const failed = ref(false);
const groups = ref<string[]>([]);
const actions = ['read', 'write', 'delete'] as const;
const tables = computed(() => [
  { label: t('ddi.accessModules'), rows: current.value?.modules || [], zones: false },
  { label: t('ddi.accessZones'), rows: current.value?.zones || [], zones: true }
]);
let generation = 0;
async function refresh(more = false) {
  const selection = user.value;
  if (!selection) return;
  const prev = current.value;
  const id = ++generation;
  busy.value = true;
  failed.value = false;
  try {
    const res = await previewAccess(selection.id, Boolean(prev?.bound), [...groups.value], more ? prev?.next : undefined);
    if (id !== generation) return;
    if (more && prev?.next) res.zones = [...(prev.zones || []), ...(res.zones || [])];
    current.value = res;
  } catch {
    if (generation === id) failed.value = true;
  } finally {
    if (generation === id) busy.value = false;
  }
}
watch(user, selection => {
  generation++;
  groups.value = [];
  current.value = undefined;
  if (selection) void refresh();
}, { immediate: true });
function permission(resource: string, action: string) {
  const r = `perm.resource.${resource}`;
  const a = `perm.action.${action}`;
  return te(r) && te(a) ? `${t(r)} · ${t(a)}` : t('ddi.unknown');
}
</script>

<template>
  <ToolDrawer :visible="Boolean(user)" :header="t('ddi.accessPreview')" size="min(580px, 100vw)" @close="user = null">
    <div v-if="user" class="access" data-testid="access-preview" :aria-busy="busy">
      <strong>{{ user.username }}</strong>
      <p>{{ t('ddi.accessIntro') }}</p>
      <div v-if="current" class="tags">
        <TTag variant="light">{{ current.bound ? t('ddi.accessExternal') : t('ddi.accessLocal') }}</TTag>
        <TTag v-if="!current.enabled" theme="danger" variant="light">{{ t('ddi.accessDisabled') }}</TTag>
      </div>
      <div v-if="current?.bound">
        <h3>{{ t('ddi.accessGroups') }}</h3>
        <TSelect
          v-model="groups" :options="current.groups.map(value => ({ value, label: value }))" multiple filterable clearable
          :disabled="!current.enabled" :placeholder="t('ddi.accessGroups')" @change="refresh()"
        />
      </div>
      <TLoading v-if="busy" size="small" />
      <TAlert v-else-if="failed" theme="error" :message="t('common.failed')">
        <template #operation><TButton variant="text" @click="refresh()">{{ t('common.retry') }}</TButton></template>
      </TAlert>
      <template v-else-if="current">
        <section>
          <h3>{{ t('ddi.accessAssignment') }}</h3>
          <div class="tags">
            <TTag v-for="role in current.roles" :key="role.id" theme="primary" variant="light">{{ role.name }}</TTag>
            <p v-if="!current.roles.length">{{ t('ddi.accessNone') }}</p>
          </div>
        </section>
        <template v-for="table in tables" :key="table.label">
          <section v-if="table.rows.length">
            <h3>{{ table.label }}</h3>
            <p v-if="table.zones">{{ t('ddi.accessZoneHint') }}</p>
            <table :aria-label="table.label">
              <thead>
                <tr>
                  <th scope="col">{{ t('ddi.accessSubject') }}</th>
                  <th v-for="action in actions" :key="action" scope="col">{{ t(`perm.action.${action}`) }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="row in table.rows" :key="row.id">
                  <th scope="row">{{ table.zones ? row.name : t(`perm.resource.${row.id}`) }}</th>
                  <td v-for="action in actions" :key="action" :class="{ allowed: row[action] }">
                    {{ row[action] ? t('ddi.accessAllow') : t('ddi.accessDeny') }}
                  </td>
                </tr>
              </tbody>
            </table>
          </section>
        </template>
        <TButton v-if="current.next" variant="outline" @click="refresh(true)">{{ t('ddi.accessMore') }}</TButton>
        <details v-if="current.permissions.length">
          <summary>{{ t('admin.roles.permissions') }} ({{ current.permissions.length }})</summary>
          <div class="tags">
            <TTag v-for="p in current.permissions" :key="p.resource + p.action" variant="light">{{ permission(p.resource, p.action) }}</TTag>
          </div>
        </details>
      </template>
    </div>
  </ToolDrawer>
</template>

<style scoped>
.access { display:grid; gap:16px; overflow-wrap:anywhere; }
strong {font-size:18px}
h3,summary { font-size:14px; font-weight:600; margin:0 0 8px }
summary {cursor:pointer}
p {margin:0;color:var(--td-text-color-secondary); line-height:1.6}
.tags { display:flex;gap:6px;flex-wrap:wrap }
table { width:100%; table-layout:fixed; border-collapse:collapse; font-size:13px }
th,td { text-align:center; padding:9px 2px; border-bottom:1px solid var(--td-component-stroke) }
th {font-weight:500}
th:first-child { width:43%; text-align:left }
td {color:var(--td-text-color-secondary)}
.allowed { color:var(--td-success-color-7); font-weight:600 }
</style>
