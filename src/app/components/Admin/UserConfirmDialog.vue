<template>
  <BaseDialog :trigger-class="triggerClass" :trigger-disabled="triggerDisabled">
    <template #trigger><slot /></template>
    <template #title>{{ title }}</template>
    <template #description>{{ description }}</template>
    <template #actions>
      <DialogClose as-child>
        <BaseSecondaryButton>
          {{ $t('common.actions.cancel') }}
        </BaseSecondaryButton>
      </DialogClose>
      <DialogClose as-child>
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
  description: string;
  actionLabel: string;
}>();
</script>
