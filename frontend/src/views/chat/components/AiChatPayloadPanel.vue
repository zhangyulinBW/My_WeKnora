<template>
  <div class="ai-payload-panel">
    <details class="ai-payload-panel__box">
      <summary class="ai-payload-panel__summary">
        <t-icon name="code" size="14px" class="ai-payload-panel__icon" />
        <span class="ai-payload-panel__label">{{ label }}</span>
        <span v-if="tagText" class="ai-payload-panel__tag">{{ tagText }}</span>
        <span class="ai-payload-panel__spacer" />
        <t-button
          variant="text"
          size="small"
          class="ai-payload-panel__copy"
          :title="t('common.copy')"
          @click.stop.prevent="handleCopy"
        >
          <template #icon><t-icon name="copy" /></template>
        </t-button>
      </summary>
      <pre class="ai-payload-panel__pre">{{ prettyJson }}</pre>
    </details>
  </div>
</template>

<script setup>
import { computed } from 'vue';
import { useI18n } from 'vue-i18n';
import { copyWithToast } from '@/utils/clipboard';

// ai_chat 结构化载荷（ai_chat_payload 列）：官方历史接口随消息返回，
// 本组件以折叠面板展示其 JSON。assistant 行是终止事件载荷（返回），
// user 行是请求载荷（direction=request），label/tag 按方向区分。
// 标题栏右侧提供复制按钮：把完整 JSON 写入剪贴板（无需展开面板）。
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

// 复制完整载荷 JSON 到剪贴板；click.stop.prevent 避免触发 <summary> 的展开/收起。
const handleCopy = () => {
  copyWithToast(prettyJson.value, 'common.copySuccess', 'common.copyFailed');
};
</script>

<style scoped>
.ai-payload-panel {
  margin: 6px 0 2px;
}

.ai-payload-panel__box {
  border: 1px solid var(--td-component-stroke, #e7e7e7);
  border-radius: 8px;
  background: var(--td-bg-color-secondarycontainer, #f8f9fa);
  overflow: hidden;
}

.ai-payload-panel__summary {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 10px;
  cursor: pointer;
  user-select: none;
  color: var(--td-text-color-secondary, #666);
  font-size: 12px;
  list-style: none;
}

.ai-payload-panel__summary::-webkit-details-marker {
  display: none;
}

.ai-payload-panel__summary::before {
  content: '▸';
  font-size: 10px;
  transition: transform 0.15s ease;
}

.ai-payload-panel__box[open] .ai-payload-panel__summary::before {
  transform: rotate(90deg);
}

.ai-payload-panel__icon {
  flex-shrink: 0;
}

.ai-payload-panel__label {
  flex-shrink: 0;
}

.ai-payload-panel__tag {
  padding: 0 6px;
  border-radius: 4px;
  background: var(--td-brand-color-light, #f2f7ff);
  color: var(--td-brand-color, #0052d9);
  font-family: monospace;
  font-size: 11px;
}

/* 把复制按钮推到行尾 */
.ai-payload-panel__spacer {
  flex: 1;
}

.ai-payload-panel__copy {
  flex-shrink: 0;
  padding: 0 4px;
  color: var(--td-text-color-placeholder, #999);
}

.ai-payload-panel__copy:hover {
  color: var(--td-brand-color, #0052d9);
}

.ai-payload-panel__pre {
  margin: 0;
  padding: 8px 12px;
  border-top: 1px solid var(--td-component-stroke, #e7e7e7);
  max-height: 320px;
  overflow: auto;
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-all;
  color: var(--td-text-color-primary, #333);
}
</style>
