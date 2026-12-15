<template>
  <div class="ai-payload-panel">
    <details class="ai-payload-panel__box">
      <summary class="ai-payload-panel__summary">
        <t-icon name="code" size="14px" class="ai-payload-panel__icon" />
        <span class="ai-payload-panel__label">{{ label }}</span>
        <span v-if="tagText" class="ai-payload-panel__tag">{{ tagText }}</span>
      </summary>
      <pre class="ai-payload-panel__pre">{{ prettyJson }}</pre>
    </details>
  </div>
</template>

<script setup>
import { computed } from 'vue';
import { useI18n } from 'vue-i18n';

// ai_chat 结构化载荷（ai_chat_payload 列）：官方历史接口随消息返回，
// 本组件以折叠面板展示其 JSON。assistant 行是终止事件载荷（返回），
// user 行是请求载荷（direction=request），label/tag 按方向区分。
const props = defineProps({
  payload: { type: Object, default: null },
});

const { t } = useI18n();

const isRequest = computed(() => props.payload?.direction === 'request');
const label = computed(() => (isRequest.value ? t('chat.aiRequestPayload') : t('chat.aiResponsePayload')));
const tagText = computed(() => String(props.payload?.eventType || props.payload?.type || ''));
const prettyJson = computed(() => {
  try {
    return JSON.stringify(props.payload, null, 2);
  } catch {
    return String(props.payload);
  }
});
</script>

<style scoped>
.ai-payload-panel {
  margin: 6px 0 2px;
}

.ai-payload-panel__box {
  border: 1px solid var(--td-component-stroke);
  border-radius: var(--app-radius-md);
  background: var(--td-bg-color-secondarycontainer);
  overflow: hidden;
}

.ai-payload-panel__summary {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 10px;
  cursor: pointer;
  user-select: none;
  color: var(--td-text-color-secondary);
  font-size: var(--app-text-sm);
  list-style: none;
}

.ai-payload-panel__summary::-webkit-details-marker {
  display: none;
}

.ai-payload-panel__summary::before {
  content: '▸';
  font-size: var(--app-text-2xs);
  transition: transform var(--app-motion-fast) ease;
}

.ai-payload-panel__box[open] .ai-payload-panel__summary::before {
  transform: rotate(90deg);
}

.ai-payload-panel__tag {
  padding: 0 6px;
  border-radius: var(--app-radius-xs);
  background: var(--td-brand-color-light);
  color: var(--td-brand-color);
  font-family: monospace;
  font-size: var(--app-text-xs);
}

.ai-payload-panel__pre {
  margin: 0;
  padding: 8px 12px;
  border-top: 1px solid var(--td-component-stroke);
  max-height: 320px;
  overflow: auto;
  font-size: var(--app-text-sm);
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-all;
  color: var(--td-text-color-primary);
}
</style>
