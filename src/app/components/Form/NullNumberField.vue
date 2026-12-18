<template>
  <FormFieldLabel :id="id" :label="label" :description="description" />
  <BaseInput
    :id="id"
    v-model.number="data"
    :name="id"
    type="number"
    :step="keepLegacyValue ? 'any' : undefined"
    :min="keepLegacyValue ? undefined : 0"
  />
</template>

<script lang="ts" setup>
const props = defineProps<{
  id: string;
  label: string;
  description?: string;
  savedValue?: number | null;
}>();

const data = defineModel<number | null>({
  set(value) {
    const temp = value ?? null;
    if (temp === 0) {
      return null;
    }
    if ((temp as string | null) === '') {
      return null;
    }
    return temp;
  },
});

// Older junk settings can be fractional or negative. On edit, anchor the
// integer step at zero even if SSR supplied a fractional value attribute.
const keepLegacyValue = computed(
  () =>
    typeof props.savedValue === 'number' &&
    data.value === props.savedValue &&
    (props.savedValue < 0 || !Number.isInteger(props.savedValue))
);
</script>
