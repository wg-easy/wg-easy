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
// The API caps a page at 100 users, so fetch every page.
const PAGE_SIZE = 100;
// Forwards the request's cookies during SSR; a bare $fetch would not.
const requestFetch = useRequestFetch();
async function loadUsers() {
  const users: AdminUserPage['users'] = [];
  for (let page = 1; ; page++) {
    const result = await requestFetch<AdminUserPage>('/api/admin/users', {
      query: { pageSize: PAGE_SIZE, sortBy: 'name', page },
    });
    users.push(...result.users);
    if (result.users.length === 0 || users.length >= result.total) {
      return users;
    }
  }
}
const { data: users } = canAssign.value
  ? await useAsyncData('client-owner-users', loadUsers)
  : { data: ref<AdminUserPage['users'] | null>(null) };
const options = computed(() => {
  const list = (users.value ?? [])
    // Keep the current owner selectable even if that user was disabled later.
    .filter((user) => user.enabled || user.id === owner.value)
    .map((user) => ({
      value: user.id,
      label: `${user.name} (@${user.username})`,
    }));
  // Keep the current owner visible while the list is loading or incomplete.
  if (owner.value !== undefined && !list.some((o) => o.value === owner.value)) {
    list.push({ value: owner.value, label: `#${owner.value}` });
  }
  return list;
});
</script>
