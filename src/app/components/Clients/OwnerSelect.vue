<template>
  <template v-if="canAssign && options.length">
    <FormFieldLabel
      id="client-owner"
      :label="$t('clients.fields.owner.label')"
      :description="$t('clients.fields.owner.description')"
    />
    <BaseSelect
      id="client-owner"
      v-model="owner"
      :label="$t('clients.fields.owner.label')"
      :options="options"
      :show-value="false"
    />
  </template>
</template>

<script lang="ts" setup>
import type { AdminUserPage } from '#shared/contracts/identity';

const owner = defineModel<number>();

const authStore = useAuthStore();
const canAssign = computed(
  () =>
    !!authStore.userData && hasPermissions(authStore.userData, 'users', 'list')
);

// Only administrators can list users, so other roles never send this request.
// The API caps a page at 100 users.
const { data } = canAssign.value
  ? await useFetch<AdminUserPage>('/api/admin/users', {
      query: { pageSize: 100, sortBy: 'name' },
    })
  : { data: ref<AdminUserPage | null>(null) };

const options = computed(() =>
  (data.value?.users ?? [])
    // Keep the current owner selectable even if that user was disabled later.
    .filter((user) => user.enabled || user.id === owner.value)
    .map((user) => ({
      value: user.id,
      label: `${user.name} (@${user.username})`,
    }))
);
</script>
