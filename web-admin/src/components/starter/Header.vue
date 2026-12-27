<script setup lang="ts">
import { useVisiblePoll } from '@/composables/useVisiblePoll';
import { computed, onMounted, onUnmounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { useAuthStore } from '@/store/modules/auth';
import { $t, getLocale } from '@/locales';
import { useAppStore } from '@/store/modules/app';
import { useThemeStore } from '@/store/modules/theme';
import { accessibleNav, NAV, navParent, PATHS } from '@/components/starter/nav';
import { listIPAMAddresses, listIPAMSubnets } from '@/service/api/goddi/ipam';
import { getConfigReplicationStatus } from '@/service/api/goddi/ha';
import { getHAStatus } from '@/service/api/goddi/ha';
import NodeModeBadge from '@/components/NodeModeBadge.vue';
import { haStateLabel } from '@/composables/useDhcpStatusLabels';
import StarterLanguageSwitcher from '@/components/starter/LanguageSwitcher.vue';

defineOptions({ name: 'StarterHeader' });
const { collapsed, horizontal, active } = defineProps<{ collapsed: boolean; horizontal: boolean; active: string }>();
const emit = defineEmits<{ (e: 'toggleCollapse'): void; (e: 'menuChange', value: string): void }>();
const route = useRoute();
const router = useRouter();
const authStore = useAuthStore();
const appStore = useAppStore();
const themeStore = useThemeStore();
interface BreadcrumbCrumb {
  key: string;
  label: string;
  to?: { name: string };
  current?: boolean;
}

function crumbLabel(meta: { i18nKey?: unknown; title?: unknown } | undefined, fallback: string): string {
  const i18nKey = meta?.i18nKey;
  if (i18nKey) return String($t(i18nKey as any));
  return String(meta?.title || fallback);
}

// The devflow theme leaves breadcrumb.visible false, so it stays hidden by default.
const breadcrumbVisible = computed(() => themeStore.header?.breadcrumb?.visible === true);
const breadcrumbLabel = computed(() => (getLocale() === 'zh-CN' ? '面包屑导航' : 'Breadcrumb'));

/**
 * Build the chain from the matched records. Unnamed layout wrappers and
 * constant pages (login/errors) are skipped; the current leaf stays as text.
 */
const breadcrumbs = computed<BreadcrumbCrumb[]>(() => {
  const matched = route.matched.filter(record => {
    const name = String(record.name ?? '');
    return Boolean(name) && name !== 'root' && !record.meta?.constant;
  });

  const items: BreadcrumbCrumb[] = matched.map((record, index) => {
    const key = String(record.name);
    const current = index === matched.length - 1;
    return {
      key,
      label: crumbLabel(record.meta, key),
      ...(!current && !record.path.includes(':') ? { to: { name: key } } : {}),
      ...(current ? { current: true } : {})
    };
  });

  // Hidden detail routes (e.g. dns_zone-detail) declare the list route that
  // should remain visible as their parent in the hierarchy.
  const activeMenuName = route.meta?.activeMenu ? String(route.meta.activeMenu) : '';
  if (activeMenuName && !items.some(item => item.key === activeMenuName)) {
    const parent = router.getRoutes().find(record => record.name === activeMenuName);
    if (parent) {
      items.splice(Math.max(items.length - 1, 0), 0, {
        key: activeMenuName,
        label: crumbLabel(parent.meta, activeMenuName),
        to: { name: activeMenuName }
      });
    }
  }

  const group = navParent(activeMenuName || String(route.name));
  if (group && !items.some(item => item.key === group.key)) {
    // A menu group can span multiple URL namespaces. It has no destination of its own.
    const routeGroup = matched.find(record => record.children.length && record.name !== route.name);
    const index = items.findIndex(item => item.key === routeGroup?.name);
    items.splice(Math.max(index, 0), index >= 0 ? 1 : 0, { key: group.key, label: String($t(group.labelKey as any)) });
  }
  return items;
});

const navItems = computed(() => accessibleNav(NAV, (resource, action) => authStore.hasPermission(resource, action)));
const searchItems = computed(() => {
  const flatten = (items: typeof NAV): Array<{ key: string; label: string }> =>
    items.flatMap(item => [
      ...(item.children ? flatten(item.children) : []),
      ...(!item.children ? [{ key: item.key, label: String($t(item.labelKey as any)) }] : [])
    ]);
  return flatten(navItems.value);
});

/**
 * Starter-style quick search: results appear as you type instead of requiring
 * Enter, and an empty result set is reported rather than silently ignored.
 *
 * PL04 (UI22) extends the menu search into an associated search: an address or
 * subnet query also hits the real IPAM API, and each hit carries its source so
 * an operator can tell a page they can navigate to from an object the IPAM
 * space holds.
 */
const searchOpen = ref(false);

interface SearchHit {
  kind: 'page' | 'address' | 'subnet';
  key: string;
  label: string;
  detail: string;
  to?: string;
  query?: string;
}

const ipamHits = ref<SearchHit[]>([]);
const ipamSearching = ref(false);
let ipamSearchSeq = 0;

const quickSearchText = ref('');
const quickSearch = computed({
  get: () => quickSearchText.value,
  set: (v: string) => { quickSearchText.value = v; }
});
// A watcher on the bound model catches every change, including those TDesign
// emits without a native input event. The query is captured per result so a
// stale lookup cannot leak into a newer panel.
watch(quickSearchText, (v) => {
  const q = v.trim();
  if (!q) {
    ipamSearchSeq += 1;
    ipamHits.value = [];
    return;
  }
  void searchIpam(q);
});
const searchResults = computed<SearchHit[]>(() => {
  const query = quickSearch.value.trim().toLowerCase();
  if (!query) return [];
  const pages: SearchHit[] = searchItems.value
    .filter(item => item.label.toLowerCase().includes(query) || item.key.toLowerCase().includes(query))
    .slice(0, 8)
    .map(item => ({ kind: 'page', key: item.key, label: item.label, detail: $t('common.globalSearchSources.page') }));
  // IPAM hits come from the API, not the menu, and land after the page hits.
  const ipam = ipamHits.value.filter(hit => hit.query === query);
  return [...pages, ...ipam].slice(0, 12);
});

async function searchIpam(query: string) {
  if (!authStore.hasPermission('ipam', 'read')) return;
  const seq = ++ipamSearchSeq;
  ipamSearching.value = true;
  try {
    // The v1 list endpoint filters by an exact `ip` and by `subnet_id`, not by
    // a fuzzy `q`, so the associated search narrows the space first: an IP-ish
    // query targets the subnet whose CIDR the query falls inside, then pages
    // through that subnet filtering locally. It never claims a server-side
    // text search it cannot perform.
    const needle = query.toLowerCase();
    const items: Array<{ id: string; ip_address?: string; cidr?: string; kind?: string; name?: string; hostname?: string }> = [];
    const subnetsResult = await listIPAMSubnets({ page: 1, page_size: 100 });
    if (seq !== ipamSearchSeq) return;
    const allSubnets = (Array.isArray(subnetsResult?.data) ? subnetsResult.data : []) as Array<{ id: string; cidr?: string }>;
    const qIsIpish = /^\d{1,3}(\.\d{1,3}){0,3}$/.test(query);
    const target = qIsIpish
      ? allSubnets.find(sn => {
          const [net, bitsStr] = String(sn.cidr ?? '').split('/');
          const bits = Number(bitsStr);
          if (!net || Number.isNaN(bits)) return false;
          const qParts = query.split('.').map(Number);
          const nParts = net.split('.').map(Number);
          if (qParts.length !== 4 || nParts.length !== 4) return false;
          const toInt = (o: number[]) => ((o[0] << 24) | (o[1] << 16) | (o[2] << 8) | o[3]) >>> 0;
          const mask = bits === 0 ? 0 : (0xFFFFFFFF << (32 - bits)) >>> 0;
          return (toInt(qParts) & mask) === (toInt(nParts) & mask);
        })
      : undefined;
    for (let pageNum = 1; pageNum <= 6 && items.length < 5; pageNum += 1) {
      const result = await listIPAMAddresses(
        target ? { subnet_id: target.id, page: pageNum, page_size: 50 } : { page: pageNum, page_size: 50 }
      );
      if (seq !== ipamSearchSeq) return; // a newer query superseded this one
      const rows = Array.isArray(result?.data) ? result.data : [];
      if (!rows.length) break; // the space is exhausted
      for (const a of rows as Array<{ id: string; ip_address?: string; cidr?: string; kind?: string; name?: string; hostname?: string }>) {
        if (items.length >= 5) break;
        if (String(a.ip_address ?? '').toLowerCase().includes(needle) ||
            String(a.hostname ?? '').toLowerCase().includes(needle) ||
            String(a.cidr ?? '').toLowerCase().includes(needle)) {
          items.push(a);
        }
      }
    }
    ipamHits.value = items.map((a: { id: string; ip_address?: string; cidr?: string; kind?: string; name?: string }) => {
      const isSubnet = a.kind === 'SUBNET' || Boolean(a.cidr);
      return {
        kind: isSubnet ? 'subnet' : 'address',
        key: a.id,
        label: isSubnet ? String(a.cidr ?? a.name ?? a.id) : String(a.ip_address ?? a.id),
        detail: isSubnet ? $t('common.globalSearchSources.subnet') : $t('common.globalSearchSources.address'),
        to: '/ipam/addresses',
        query
      };
    });
  } catch {
    // A failed associated search must not break the menu search: the panel
    // simply shows pages only, and the error is visible in the network layer.
    if (seq === ipamSearchSeq) ipamHits.value = [];
  } finally {
    if (seq === ipamSearchSeq) ipamSearching.value = false;
  }
}


function goToResult(hit: SearchHit) {
  searchOpen.value = false;
  quickSearchText.value = '';
  ipamHits.value = [];
  if (hit.to) {
    void router.push(hit.to);
    return;
  }
  const path = PATHS[hit.key];
  if (!path) return;
  void router.push(path);
}

function handleQuickSearch() {
  const first = searchResults.value[0];
  if (first) goToResult(first);
}

function onSearchFocus() {
  searchOpen.value = Boolean(quickSearch.value.trim());
}

function onSearchBlur() {
  // Delay so a click on a result registers before the panel unmounts.
  window.setTimeout(() => {
    searchOpen.value = false;
  }, 150);
}

// --- Notification center (real signals only) ---
// Decision: the starter header shows a notification bell, but GoDDI has no
// notification API. Rather than a decorative empty bell, surface the two
// health signals the console already owns: HA state and config replication.
interface HeaderNotice {
  key: string;
  label: string;
  theme: 'warning' | 'error';
  to: string;
}

const notices = ref<HeaderNotice[]>([]);

async function refreshNotices() {
  if (!authStore.hasPermission('settings', 'read')) {
    notices.value = [];
    return;
  }
  const found: HeaderNotice[] = [];
  const [ha, repl] = await Promise.allSettled([getHAStatus(), getConfigReplicationStatus()]);

  if (ha.status === 'fulfilled') {
    const state = String((ha.value as { state?: string })?.state || '');
    if (state && !['primary', 'standalone', 'active', 'single', 'disabled'].includes(state)) {
      found.push({ key: 'ha', label: $t('haStatus.state') + '：' + haStateLabel($t, state), theme: 'warning', to: '/dhcp/ha' });
    }
  }
  if (repl.status === 'fulfilled') {
    const r = repl.value as { healthy?: boolean; last_error?: string };
    if (r && r.healthy === false) {
      found.push({
        key: 'repl',
        label: $t('haStatus.replAlertTitle') + (r.last_error ? '：' + r.last_error : ''),
        theme: 'error',
        to: '/settings/config-versions'
      });
    }
  }
  notices.value = found;
}

useVisiblePoll(refreshNotices, 30000);

function openNotice(notice: HeaderNotice) {
  void router.push(notice.to);
}

// --- Fullscreen (native browser capability) ---
const isFullscreen = ref(false);
function syncFullscreen() {
  isFullscreen.value = Boolean(document.fullscreenElement);
}
async function toggleFullscreen() {
  if (document.fullscreenElement) {
    await document.exitFullscreen();
  } else {
    await document.documentElement.requestFullscreen();
  }
  syncFullscreen();
}
onMounted(() => document.addEventListener('fullscreenchange', syncFullscreen));
onUnmounted(() => document.removeEventListener('fullscreenchange', syncFullscreen));

const userMenuItems = computed(() => [
  { content: $t('sessions.title'), value: 'sessions' },
  { content: $t('common.logout'), value: 'logout' }
]);

// TDesign's Dropdown click handler passes the clicked option object (plus a
// context), not the option's value. String(value) therefore produced
// "[object Object]" and both entries silently did nothing. Normalise the same
// way the language switcher does: accept a bare string, otherwise read
// `value.value` from the option object.
async function handleUserMenu(value: unknown) {
  const raw = value as { value?: unknown } | string | undefined;
  const action = typeof raw === 'string' ? raw : String((raw as { value?: unknown })?.value ?? '');
  if (action === 'sessions') {
    await router.push('/admin/sessions');
    return;
  }
  if (action === 'logout') await handleLogout();
}

const userName = computed(() => authStore.userInfo.userName || 'Admin');
async function handleLogout() {
  await authStore.resetStore();
  await router.push('/login');
}
function menuChange(value: string) { emit('menuChange', value); }
</script>

<template>
  <THeader class="td-header" :class="{ 'td-header-horizontal': horizontal }">
    <TButton v-if="!horizontal" variant="text" shape="square" :aria-label="collapsed ? $t('icon.expand') : $t('icon.collapse')" @click="emit('toggleCollapse')">
      <TIcon :name="collapsed ? 'menu-unfold' : 'menu-fold'" size="20px" />
    </TButton>
    <div class="td-quick-search-wrap">
      <TInput
        v-model="quickSearch"
        class="td-quick-search"
        :placeholder="$t('common.search')"
        :aria-label="$t('common.search')"
        clearable
        @enter="handleQuickSearch"
        @focus="onSearchFocus"
        @blur="onSearchBlur"
        @change="onSearchFocus"
      >
        <template #prefix-icon><TIcon name="search" /></template>
      </TInput>
      <div v-if="searchOpen" class="td-search-panel" role="listbox" :aria-label="$t('common.search')">
        <button
          v-for="item in searchResults"
          :key="item.kind + '-' + item.key"
          type="button"
          role="option"
          :aria-selected="false"
          class="td-search-item"
          @mousedown.prevent="goToResult(item)"
        >
          <TIcon name="search" />
          <span>{{ item.label }}</span>
          <span class="td-search-source">{{ item.detail }}</span>
        </button>
        <p v-if="!searchResults.length" class="td-search-empty" role="status">
          {{ $t('common.searchNoResult') }}
        </p>
      </div>
    </div>
    <nav v-if="breadcrumbVisible && breadcrumbs.length" class="td-breadcrumb" :aria-label="breadcrumbLabel">
      <TBreadcrumb>
        <TBreadcrumbItem
          v-for="crumb in breadcrumbs"
          :key="crumb.key"
          :to="crumb.to"
          :aria-current="crumb.current ? 'page' : undefined"
        >
          {{ crumb.label }}
        </TBreadcrumbItem>
      </TBreadcrumb>
    </nav>
    <!--
 Top menu: one entry per top-level group, in navigation order. Mixing
         TMenuItem and TSubmenu via two filtered v-for loops made TDesign render
         each submenu title as a second clickable item; build the list once.
-->
    <TMenu v-if="horizontal" :value="active" theme="light" class="td-top-menu" @change="menuChange">
      <template v-for="item in navItems" :key="item.key">
        <TSubmenu v-if="item.children && item.children.length" :value="item.key">
          <template #icon><TIcon :name="item.icon" /></template>
          <template #title>{{ $t(item.labelKey as any) }}</template>
          <TMenuItem v-for="child in item.children" :key="child.key" :value="child.key">
            <template #icon><TIcon :name="child.icon" /></template>
            {{ $t(child.labelKey as any) }}
          </TMenuItem>
        </TSubmenu>
        <TMenuItem v-else :value="item.key">
          <template #icon><TIcon :name="item.icon" /></template>
          {{ $t(item.labelKey as any) }}
        </TMenuItem>
      </template>
    </TMenu>
    <div class="td-header-right">
      <NodeModeBadge v-if="authStore.hasPermission('settings', 'read')" />
      <StarterLanguageSwitcher />
      <TPopup trigger="click" placement="bottom-right" :overlay-inner-style="{ padding: '0' }">
        <template #content>
          <div class="td-notice-panel">
            <div class="td-notice-header">{{ $t('common.notifications') }}</div>
            <div v-if="!notices.length" class="td-notice-empty">{{ $t('common.noNotifications') }}</div>
            <button
              v-for="notice in notices"
              :key="notice.key"
              type="button"
              class="td-notice-item"
              :class="'td-notice-item--' + notice.theme"
              @click="openNotice(notice)"
            >
              <TIcon :name="notice.theme === 'error' ? 'error-circle' : 'error-triangle'" />
              <span>{{ notice.label }}</span>
            </button>
          </div>
        </template>
        <TBadge :count="notices.length" :offset="[-2, 2]">
          <TButton variant="text" shape="square" :aria-label="$t('common.notifications')">
            <TIcon name="notification" size="18px" />
          </TButton>
        </TBadge>
      </TPopup>
      <TButton
        variant="text"
        shape="square"
        :aria-label="isFullscreen ? $t('icon.fullscreenExit') : $t('icon.fullscreen')"
        @click="toggleFullscreen"
      >
        <TIcon :name="isFullscreen ? 'fullscreen-exit' : 'fullscreen'" size="18px" />
      </TButton>
      <TButton variant="text" shape="square" :aria-label="$t('theme.themeDrawerTitle')" @click="appStore.openThemeDrawer()">
        <TIcon name="setting" size="18px" />
      </TButton>
      <TDropdown :options="userMenuItems" @click="handleUserMenu">
        <TButton variant="text" :aria-label="$t('common.logout')">
          <TIcon name="user-circle" size="18px" />
          <span class="td-user">{{ userName }}</span>
        </TButton>
      </TDropdown>
    </div>
  </THeader>
</template>

<style scoped>
.td-search-source {
  margin-left: auto;
  font-size: 12px;
  color: var(--td-text-color-secondary);
}

.td-quick-search {
  width: 240px;
  max-width: 32vw;
}
.td-notice-panel {
  width: 320px;
  max-height: 360px;
  overflow-y: auto;
  padding: 8px;
}
.td-notice-header {
  padding: 4px 8px 8px;
  font: var(--td-font-title-small);
  color: var(--td-text-color-primary);
}
.td-notice-empty {
  padding: 24px 8px;
  text-align: center;
  color: var(--td-text-color-placeholder);
  font-size: 12px;
}
.td-notice-item {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  width: 100%;
  padding: 8px;
  border: 0;
  border-radius: var(--td-radius-default);
  background: transparent;
  color: var(--td-text-color-primary);
  font: var(--td-font-body-small);
  text-align: left;
  cursor: pointer;
}
.td-notice-item:hover { background: var(--td-bg-color-container-hover); }
.td-notice-item--warning .t-icon { color: var(--td-warning-color-text, var(--td-warning-color)); }
.td-notice-item--error .t-icon { color: var(--td-error-color-text, var(--td-error-color)); }
.td-breadcrumb {
  min-width: 0;
  font-size: 14px;
  color: var(--shell-text);
}
.td-breadcrumb :deep(.t-breadcrumb) {
  max-width: 100%;
  overflow: hidden;
}
@media (max-width: 640px) {
  /* Nonessential text yields to the icon-only controls on small screens. */
  .td-breadcrumb,
  .td-user,
  .td-quick-search {
    display: none;
  }
  .td-header {
    gap: 8px;
    padding: 0 10px;
  }
  .td-header-right {
    gap: 4px;
  }
}
</style>
