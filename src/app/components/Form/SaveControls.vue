<template>
  <FormActions>
    <BaseSecondaryButton
      type="button"
      :disabled="disabled"
      @click="$emit('revert')"
    >
      {{ $t('common.actions.revert') }}
    </BaseSecondaryButton>
    <BasePrimaryButton type="submit" :disabled="disabled">
      {{ $t('common.actions.save') }}
    </BasePrimaryButton>
  </FormActions>
</template>

<script setup lang="ts">
defineProps<{ disabled?: boolean }>();
defineEmits<{ revert: [] }>();
</script>
