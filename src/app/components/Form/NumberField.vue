<template>
  <FormFieldLabel :id="id" :label="label" :description="description" />
  <BaseInput
    :id="id"
    v-model.number="data"
    :name="id"
    type="number"
    :min="min"
  />
</template>

<script lang="ts" setup>
defineProps<{
  id: string;
  label: string;
  description?: string;
  min?: number;
}>();

const data = defineModel<number>();
</script>
