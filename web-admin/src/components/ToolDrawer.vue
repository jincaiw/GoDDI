<script setup lang="ts">
import { useI18n } from 'vue-i18n';
import { CloseIcon } from 'tdesign-icons-vue-next';

// Bind close-btn explicitly. TDesign treats a bare attribute as an empty string.
defineProps<{ visible: boolean; header: string; size: string }>();
const emit = defineEmits<{ close: []; 'update:visible': [value: boolean] }>();
const { t } = useI18n();
</script>

<template>
  <TDrawer
    lazy
    destroy-on-close
    :visible="visible"
    :header="header"
    :size="size"
    :close-btn="true"
    :close-on-esc-keydown="true"
    :footer="Boolean($slots.footer)"
    @close="emit('close')"
    @update:visible="emit('update:visible', $event)"
  >
    <template #closeBtn>
      <button class="drawer-close" type="button" :aria-label="t('common.close')">
        <CloseIcon aria-hidden="true" />
      </button>
    </template>
    <slot />
    <template v-if="$slots.footer" #footer><slot name="footer" /></template>
  </TDrawer>
</template>

<style scoped>
.drawer-close {
  display: grid;
  flex: none;
  place-items: center;
  width: 40px;
  height: 40px;
  padding: 0;
  border: 0;
  border-radius: var(--td-radius-medium);
  background: transparent;
  color: inherit;
  cursor: pointer;
}
.drawer-close:focus-visible {
  outline: 2px solid var(--td-brand-color);
  outline-offset: -2px;
}
</style>
