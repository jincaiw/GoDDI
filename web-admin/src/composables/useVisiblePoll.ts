import { onMounted, onUnmounted } from 'vue';

/** Keep at most one refresh active. Resume immediately when the tab returns. */
export function useVisiblePoll(refresh: () => Promise<void>, interval: number) {
  let timer: number | undefined;
  let running = false;
  let mounted = false;
  async function tick() {
    window.clearTimeout(timer);
    if (running || !mounted || document.hidden) return;
    running = true;
    try {
      await refresh();
    } finally {
      running = false;
      if (mounted && !document.hidden) timer = window.setTimeout(tick, interval);
    }
  }
  onMounted(() => {
    mounted = true;
    document.addEventListener('visibilitychange', tick);
    void tick();
  });
  onUnmounted(() => {
    mounted = false;
    document.removeEventListener('visibilitychange', tick);
    window.clearTimeout(timer);
  });
}
