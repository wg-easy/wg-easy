<template>
  <FormArrayField v-model="items" :name="name" :disabled="disabled">
    <template #empty>
      <div v-if="data === null">
        {{ emptyText || $t('common.form.nullNoItems') }}
      </div>
    </template>
  </FormArrayField>
</template>

<script lang="ts" setup>
const data = defineModel<string[] | null>();
defineProps<{ emptyText?: string[]; name: string; disabled?: boolean }>();

const items = computed({
  get: () => (data.value === null ? [] : data.value),
  set: (value: string[] | undefined) => {
    data.value = value?.length === 0 ? null : value;
  },
});
</script>
