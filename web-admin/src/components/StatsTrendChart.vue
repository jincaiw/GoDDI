<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { useThemeStore } from '@/store/modules/theme';
import type { StatsResponse } from '@/service/api/goddi/dns';

/**
 * Hand-built SVG trend chart for the DNS 查询统计 card.
 *
 * Replaces the previous ECharts implementation: with sparse or all-zero data
 * ECharts rendered a near-empty grid that read as broken, and its built-in
 * empty state ignored the surrounding card layout. This keeps the same data
 * contract (StatsResponse) while drawing grid, axes, both series and the
 * hover tooltip directly, so every state — including "no queries yet" — is
 * designed rather than defaulted.
 */
const props = defineProps<{ stats: StatsResponse | null }>();
const { t } = useI18n();
const themeStore = useThemeStore();

const wrap = ref<HTMLElement | null>(null);
const width = ref(0);
let observer: ResizeObserver | null = null;
onMounted(() => {
  if (!wrap.value) return;
  width.value = Math.round(wrap.value.getBoundingClientRect().width);
  observer = new ResizeObserver(entries => {
    for (const entry of entries) width.value = Math.round(entry.contentRect.width);
  });
  observer.observe(wrap.value);
});
onBeforeUnmount(() => {
  observer?.disconnect();
  observer = null;
});

function cssVar(name: string, fallback: string) {
  if (typeof window === 'undefined') return fallback;
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim() || fallback;
}

const tokens = computed(() => {
  void themeStore.darkMode;
  void themeStore.themeColor;
  void themeStore.otherColor;
  const dark = themeStore.darkMode;
  return {
    text: cssVar('--td-text-color-secondary', dark ? 'rgba(255, 255, 255, 0.55)' : 'rgba(0, 0, 0, 0.6)'),
    grid: cssVar('--td-border-level-1-color', dark ? '#393939' : '#e7e7e7'),
    brand: cssVar(dark ? '--td-brand-color-hover' : '--td-brand-color', dark ? '#2575e6' : '#0052D9'),
    success: cssVar('--td-success-color', '#00A870'),
    surface: cssVar('--td-bg-color-container', dark ? '#181818' : '#ffffff')
  };
});

const points = computed(() => props.stats?.series ?? []);
const hasData = computed(() => points.value.length > 0);

const HEIGHT = 320;
const PAD = { left: 48, right: 16, top: 16, bottom: 40 };
const plotH = HEIGHT - PAD.top - PAD.bottom;
const plotW = computed(() => Math.max(0, width.value - PAD.left - PAD.right));

// Nice axis ceiling so the top gridline lands on a round number.
const maxY = computed(() => {
  const peak = Math.max(1, ...points.value.flatMap(point => [point.total, point.cached]));
  const pow = 10 ** Math.floor(Math.log10(peak));
  for (const factor of [1, 2, 2.5, 5, 10]) if (factor * pow >= peak) return factor * pow;
  return 10 * pow;
});

const yPos = (value: number) => PAD.top + (1 - value / maxY.value) * plotH;
const xPos = (index: number) => {
  const n = points.value.length;
  if (n <= 1) return PAD.left + plotW.value / 2;
  return PAD.left + (index * plotW.value) / (n - 1);
};

function smoothPath(pts: Array<{ x: number; y: number }>): string {
  if (!pts.length) return '';
  if (pts.length === 1) return 'M ' + pts[0].x.toFixed(1) + ' ' + pts[0].y.toFixed(1);
  let d = 'M ' + pts[0].x.toFixed(1) + ' ' + pts[0].y.toFixed(1);
  for (let i = 0; i < pts.length - 1; i++) {
    const prev = pts[i - 1] ?? pts[i];
    const cur = pts[i];
    const next = pts[i + 1];
    const after = pts[i + 2] ?? next;
    const c1x = cur.x + (next.x - prev.x) / 6;
    const c1y = cur.y + (next.y - prev.y) / 6;
    const c2x = next.x - (after.x - cur.x) / 6;
    const c2y = next.y - (after.y - cur.y) / 6;
    d += ' C ' + c1x.toFixed(1) + ' ' + c1y.toFixed(1) + ', ' + c2x.toFixed(1) + ' ' + c2y.toFixed(1) + ', ' + next.x.toFixed(1) + ' ' + next.y.toFixed(1);
  }
  return d;
}

const seriesPts = computed(() => points.value.map((point, index) => ({ x: xPos(index), y: yPos(point.total) })));
const cachedPts = computed(() => points.value.map((point, index) => ({ x: xPos(index), y: yPos(point.cached) })));
const pathTotal = computed(() => smoothPath(seriesPts.value));
const pathCached = computed(() => smoothPath(cachedPts.value));
const baseline = computed(() => PAD.top + plotH);
const areaPath = computed(() => {
  const pts = seriesPts.value;
  if (pts.length < 2) return '';
  return smoothPath(pts) + ' L ' + pts[pts.length - 1].x.toFixed(1) + ' ' + baseline.value + ' L ' + pts[0].x.toFixed(1) + ' ' + baseline.value + ' Z';
});

const ticks = computed(() =>
  [0, 0.25, 0.5, 0.75, 1].map(factor => {
    const raw = maxY.value * factor;
    return { value: raw, label: Number(raw.toFixed(2)).toLocaleString('en-US'), y: yPos(raw) };
  })
);

function shortBucket(bucket: string): string {
  const time = bucket.match(/\s(\d{2}:\d{2})$/);
  if (time) return time[1];
  if (/^\d{4}-\d{2}-\d{2}$/.test(bucket)) return bucket.slice(5);
  return bucket;
}

const xLabels = computed(() => {
  const n = points.value.length;
  if (!n) return [];
  const step = Math.max(1, Math.ceil(n / 6));
  const labels: Array<{ index: number; text: string }> = [];
  for (let i = 0; i < n; i += step) labels.push({ index: i, text: shortBucket(points.value[i].bucket) });
  if (labels[labels.length - 1]?.index !== n - 1) labels.push({ index: n - 1, text: shortBucket(points.value[n - 1].bucket) });
  return labels.map(l => ({ index: l.index, x: xPos(l.index), text: l.text }));
});

const hoverIdx = ref(-1);
function onMove(event: MouseEvent) {
  const n = points.value.length;
  if (!n) return;
  const rect = (event.currentTarget as SVGSVGElement).getBoundingClientRect();
  const mx = event.clientX - rect.left;
  if (n === 1) { hoverIdx.value = 0; return; }
  const step = plotW.value / (n - 1);
  hoverIdx.value = Math.min(n - 1, Math.max(0, Math.round((mx - PAD.left) / step)));
}

const tipStyle = computed(() => {
  if (hoverIdx.value < 0) return {};
  const px = Math.min(Math.max(xPos(hoverIdx.value) + 12, 60), Math.max(60, width.value - 140));
  const py = Math.max(8, yPos(points.value[hoverIdx.value].total) - 16);
  return { left: px + 'px', top: py + 'px' };
});

const hasSignal = computed(() => points.value.some(point => point.total > 0 || point.cached > 0));
</script>

<template>
  <div ref="wrap" class="stats-trend">
    <template v-if="hasData && width > 0">
      <svg
        :width="width"
        :height="HEIGHT"
        class="stats-trend__svg"
        role="img"
        :aria-label="t('dashboard.dnsStats')"
        @mousemove="onMove"
        @mouseleave="hoverIdx = -1"
      >
        <defs>
          <linearGradient id="stats-trend-area" x1="0" y1="0" x2="0" y2="1">
            <stop offset="0%" :stop-color="tokens.brand" stop-opacity="0.2" />
            <stop offset="100%" :stop-color="tokens.brand" stop-opacity="0.02" />
          </linearGradient>
        </defs>
        <g v-for="tick in ticks" :key="tick.value">
          <line :x1="PAD.left" :x2="width - PAD.right" :y1="tick.y" :y2="tick.y" :stroke="tokens.grid" stroke-dasharray="4 4" />
          <text :x="PAD.left - 10" :y="tick.y + 4" text-anchor="end" class="stats-trend__tick">{{ tick.label }}</text>
        </g>
        <line :x1="PAD.left" :x2="width - PAD.right" :y1="baseline" :y2="baseline" :stroke="tokens.grid" />
        <path v-if="areaPath" :d="areaPath" fill="url(#stats-trend-area)" />
        <path :d="pathTotal" fill="none" :stroke="tokens.brand" stroke-width="2" stroke-linecap="round" />
        <path :d="pathCached" fill="none" :stroke="tokens.success" stroke-width="2" stroke-linecap="round" />
        <g v-if="hoverIdx >= 0">
          <line :x1="xPos(hoverIdx)" :x2="xPos(hoverIdx)" :y1="PAD.top" :y2="baseline" :stroke="tokens.grid" />
          <circle :cx="xPos(hoverIdx)" :cy="yPos(points[hoverIdx].total)" r="4" :fill="tokens.brand" :stroke="tokens.surface" stroke-width="1.5" />
          <circle :cx="xPos(hoverIdx)" :cy="yPos(points[hoverIdx].cached)" r="4" :fill="tokens.success" :stroke="tokens.surface" stroke-width="1.5" />
        </g>
        <text v-for="label in xLabels" :key="label.index" :x="label.x" :y="HEIGHT - 14" text-anchor="middle" class="stats-trend__tick">{{ label.text }}</text>
      </svg>
      <div class="stats-trend__legend">
        <span class="stats-trend__key"><i :style="{ background: tokens.brand }" />{{ t('dashboard.statsTotal') }}</span>
        <span class="stats-trend__key"><i :style="{ background: tokens.success }" />{{ t('dashboard.statsCached') }}</span>
      </div>
      <div v-if="hoverIdx >= 0" class="stats-trend__tip" :style="tipStyle">
        <div class="stats-trend__tip-bucket">{{ points[hoverIdx].bucket }}</div>
        <div class="stats-trend__tip-row">
          <i :style="{ background: tokens.brand }" />
          <span>{{ t('dashboard.statsTotal') }}</span>
          <b>{{ points[hoverIdx].total }}</b>
        </div>
        <div class="stats-trend__tip-row">
          <i :style="{ background: tokens.success }" />
          <span>{{ t('dashboard.statsCached') }}</span>
          <b>{{ points[hoverIdx].cached }}</b>
        </div>
      </div>
      <div v-if="!hasSignal" class="stats-trend__hint">{{ t('common.noData') }}</div>
    </template>
    <div v-else class="stats-trend__empty"><TIcon name="chart-line" size="36px" aria-hidden="true" />{{ t('common.noData') }}</div>
  </div>
</template>

<style scoped>
.stats-trend { position: relative; width: 100%; }
.stats-trend__svg { display: block; }
.stats-trend__tick { font-size: 12px; fill: var(--td-text-color-secondary); font-variant-numeric: tabular-nums; }
.stats-trend__legend { display: flex; justify-content: center; gap: var(--td-comp-margin-l); padding-top: var(--td-comp-margin-xs); }
.stats-trend__key { display: inline-flex; align-items: center; gap: 6px; font: var(--td-font-body-small); color: var(--td-text-color-secondary); }
.stats-trend__key i { width: 8px; height: 8px; border-radius: 50%; }
.stats-trend__tip {
  position: absolute;
  z-index: 10;
  min-width: 132px;
  padding: 8px 10px;
  background: var(--td-bg-color-container);
  border: 1px solid var(--td-border-level-1-color);
  border-radius: var(--td-radius-medium);
  box-shadow: var(--td-shadow-1);
  pointer-events: none;
  font: var(--td-font-body-small);
  color: var(--td-text-color-primary);
}
.stats-trend__tip-bucket { color: var(--td-text-color-secondary); margin-bottom: 4px; }
.stats-trend__tip-row { display: flex; align-items: center; gap: 6px; min-height: 20px; }
.stats-trend__tip-row b { margin-left: auto; font-variant-numeric: tabular-nums; }
.stats-trend__tip-row i { width: 8px; height: 8px; border-radius: 50%; }
.stats-trend__hint {
  position: absolute;
  inset: 0;
  display: grid;
  place-items: center;
  pointer-events: none;
  font: var(--td-font-body-medium);
  color: var(--td-text-color-placeholder);
}
.stats-trend__empty { height: 212px; display: grid; place-content: center; justify-items: center; gap: 10px; color: var(--td-text-color-secondary); background: repeating-linear-gradient(to bottom, var(--shell-border) 0 1px, transparent 1px 53px); }
</style>
