<template>
  <BaseDialog
    :trigger-class="triggerClass"
    :trigger-label="triggerLabel"
    :trigger-disabled="triggerDisabled"
  >
    <template #trigger><slot /></template>
    <template #title>{{ blockedReason ? blockedTitle : title }}</template>
    <template #description>{{ blockedReason ?? description }}</template>
    <template #actions>
      <DialogClose as-child>
        <BaseSecondaryButton>
          {{
            blockedReason
              ? $t('common.actions.close')
              : $t('common.actions.cancel')
          }}
        </BaseSecondaryButton>
      </DialogClose>
      <DialogClose v-if="!blockedReason" as-child>
        <BaseSecondaryButton class="ui-button-danger" @click="$emit('confirm')">
          {{ actionLabel }}
        </BaseSecondaryButton>
      </DialogClose>
    </template>
  </BaseDialog>
</template>

<script lang="ts" setup>
defineEmits<{ confirm: [] }>();
defineProps<{
  triggerClass?: string;
  triggerLabel?: string;
  triggerDisabled?: boolean;
  title: string;
  /** When set, the dialog only explains why the action is unavailable. */
  blockedReason?: string;
  blockedTitle?: string;
  description: string;
  actionLabel: string;
}>();
</script>
