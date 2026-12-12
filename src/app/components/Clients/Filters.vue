<template>
  <div class="grid grid-cols-2 gap-3 sm:flex sm:flex-wrap sm:items-end">
    <ClientsSelect
      :model-value="clientsStore.query.status"
      :label="$t('clients.filters.status.label')"
      :options="statusOptions"
      class="sm:w-40"
      @update:model-value="clientsStore.updateQuery({ status: $event })"
    />
    <ClientsSelect
      :model-value="clientsStore.query.expiry"
      :label="$t('clients.filters.expiry.label')"
      :options="expiryOptions"
      class="sm:w-48"
      @update:model-value="clientsStore.updateQuery({ expiry: $event })"
    />
    <ClientsSelect
      v-if="tagOptions.length > 1 || clientsStore.query.tagId !== undefined"
      :model-value="selectedTag"
      :label="$t('clients.filters.tag.label')"
      :options="tagOptions"
      class="col-span-2 sm:w-44"
      @update:model-value="selectTag"
    />
    <ClientsSort class="col-span-2 sm:ml-auto sm:w-56" />
  </div>
</template>

<script setup lang="ts">
import {
  clientExpiryFilters,
  clientStatusFilters,
} from '#shared/utils/clientList';

const clientsStore = useClientsStore();
const tagsStore = useTagsStore();
const { t } = useI18n();
const statusOptions = computed(() =>
  clientStatusFilters.map((value) => ({
    value,
    label: t(`clients.filters.status.options.${value}`),
  }))
);
const expiryOptions = computed(() =>
  clientExpiryFilters.map((value) => ({
    value,
    label: t(`clients.filters.expiry.options.${value}`),
  }))
);
// Select values are strings, so tag IDs are converted at this boundary.
const tagOptions = computed(() => [
  { value: 'all', label: t('clients.filters.tag.options.all') },
  ...(tagsStore.tags ?? []).map((tag) => ({
    value: String(tag.id),
    label: tag.name,
  })),
]);
const selectedTag = computed(() =>
  clientsStore.query.tagId === undefined
    ? 'all'
    : String(clientsStore.query.tagId)
);

function selectTag(value: string) {
  clientsStore.updateQuery({
    tagId: value === 'all' ? undefined : Number(value),
  });
}
</script>
