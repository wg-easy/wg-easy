<template>
  <div class="flex flex-col gap-4">
    <div class="flex flex-wrap items-center gap-3">
      <div class="relative min-w-48 flex-1">
        <SearchIcon
          class="pointer-events-none absolute top-3.5 left-3.5 size-4 text-subtle"
        />
        <input
          v-model="search"
          type="search"
          :placeholder="$t('admin.users.search')"
          :aria-label="$t('admin.users.search')"
          class="ui-input h-11 bg-surface pl-10"
        />
      </div>
      <AdminUserDialog @saved="refresh">
        <span class="ui-button ui-button-primary">
          <PlusIcon class="size-4" aria-hidden="true" />
          {{ $t('admin.users.create.title') }}
        </span>
      </AdminUserDialog>
    </div>

    <div class="surface overflow-x-auto">
      <table class="w-full min-w-176 text-left text-sm">
        <thead class="border-b border-line text-xs text-subtle">
          <tr>
            <th class="px-4 py-3 font-medium">
              {{ $t('common.fields.name') }}
            </th>
            <th class="px-4 py-3 font-medium">
              {{ $t('admin.users.role.label') }}
            </th>
            <th class="px-4 py-3 font-medium">
              {{ $t('admin.users.security') }}
            </th>
            <th class="px-4 py-3 font-medium">
              {{ $t('admin.users.clients') }}
            </th>
            <th class="px-4 py-3 font-medium">
              {{ $t('admin.users.enabled') }}
            </th>
            <th class="px-4 py-3 text-right font-medium">
              {{ $t('common.form.actions') }}
            </th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="row in data?.users"
            :key="row.id"
            class="border-b border-line last:border-b-0"
          >
            <td class="px-4 py-3">
              <span class="block font-medium text-foreground">
                {{ row.name }}
              </span>
              <span class="block text-xs text-subtle">
                @{{ row.username }}
                <template v-if="row.email">· {{ row.email }}</template>
              </span>
            </td>
            <td class="px-4 py-3">
              {{
                row.role === roles.ADMIN
                  ? $t('admin.users.role.admin')
                  : $t('admin.users.role.user')
              }}
            </td>
            <td class="px-4 py-3 text-xs text-muted">
              <span class="block">
                {{
                  row.hasPassword
                    ? $t('admin.users.auth.password')
                    : $t('admin.users.auth.oauthOnly')
                }}
                <template v-if="row.oauthProvider">
                  + {{ row.oauthProvider }}
                </template>
              </span>
              <span class="block">
                {{
                  row.totpVerified
                    ? $t('admin.users.twoFactor.on')
                    : $t('admin.users.twoFactor.off')
                }}
              </span>
              <AdminUserConfirmDialog
                v-if="row.totpVerified"
                trigger-class="mt-1.5 inline-flex items-center gap-1.5 rounded-md border border-line bg-surface-raised px-2 py-1 text-xs font-medium text-muted transition-colors hover:bg-surface-hover hover:text-foreground"
                :title="$t('admin.users.resetTotp.title')"
                :description="
                  $t('admin.users.resetTotp.description', {
                    name: row.username,
                  })
                "
                :action-label="$t('admin.users.resetTotp.action')"
                @confirm="resetTotp(row)"
              >
                <ShieldOffIcon class="size-3.5" aria-hidden="true" />
                {{ $t('admin.users.resetTotp.action') }}
              </AdminUserConfirmDialog>
            </td>
            <td class="px-4 py-3 tabular-nums">{{ row.clientCount }}</td>
            <td class="px-4 py-3">
              <BaseSwitch
                :id="`user-enabled-${row.id}`"
                :model-value="row.enabled"
                :disabled="row.id === authStore.userData?.id"
                :aria-label="$t('admin.users.enabled')"
                @update:model-value="(value) => setEnabled(row, !!value)"
              />
            </td>
            <td class="px-4 py-3">
              <div class="flex justify-end gap-1.5">
                <AdminUserDialog
                  :user="row"
                  trigger-class="icon-button"
                  :trigger-label="$t('admin.users.edit.title')"
                  @saved="refresh"
                >
                  <PencilIcon class="size-4" aria-hidden="true" />
                </AdminUserDialog>
                <AdminUserPasswordDialog
                  :user="row"
                  trigger-class="icon-button"
                  :trigger-label="$t('admin.users.password.title')"
                  @saved="afterCredentialReset(row)"
                >
                  <KeyRoundIcon class="size-4" aria-hidden="true" />
                </AdminUserPasswordDialog>
                <AdminUserConfirmDialog
                  trigger-class="icon-button"
                  :trigger-label="$t('admin.users.delete.title')"
                  :title="$t('admin.users.delete.title')"
                  :blocked-title="$t('admin.users.delete.cannot')"
                  :blocked-reason="deleteBlockedReason(row)"
                  :description="deleteDescription(row)"
                  :action-label="$t('admin.users.delete.title')"
                  @confirm="remove(row)"
                >
                  <Trash2Icon class="size-4" aria-hidden="true" />
                </AdminUserConfirmDialog>
              </div>
            </td>
          </tr>
          <tr v-if="data && data.users.length === 0">
            <td colspan="6" class="px-4 py-8 text-center text-subtle">
              {{ $t('admin.users.empty') }}
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <div
      v-if="data"
      class="flex items-center justify-between text-xs text-subtle"
    >
      <span class="tabular-nums" role="status">
        {{ $t('admin.users.total', { total: data.total }) }}
      </span>
      <div class="flex items-center gap-2">
        <button
          class="icon-button"
          :disabled="data.page <= 1"
          :aria-label="$t('clients.pagination.previous')"
          @click="query.page = data.page - 1"
        >
          <ChevronLeftIcon class="size-4" aria-hidden="true" />
        </button>
        <span class="tabular-nums">{{ data.page }} / {{ pageCount }}</span>
        <button
          class="icon-button"
          :disabled="data.page >= pageCount"
          :aria-label="$t('clients.pagination.next')"
          @click="query.page = data.page + 1"
        >
          <ChevronRightIcon class="size-4" aria-hidden="true" />
        </button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import {
  ChevronLeftIcon,
  ChevronRightIcon,
  KeyRoundIcon,
  PencilIcon,
  PlusIcon,
  SearchIcon,
  ShieldOffIcon,
  Trash2Icon,
} from '@lucide/vue';

import type { AdminUser, AdminUserPage } from '#shared/contracts/identity';
import { roles } from '#shared/utils/permissions';
import { $fetch } from '#imports';

const { t } = useI18n();
const authStore = useAuthStore();

const search = ref('');
const query = reactive({
  filter: undefined as string | undefined,
  page: 1,
  pageSize: 25,
});

const applySearch = useDebounceFn((value: string) => {
  query.filter = value.trim() || undefined;
  query.page = 1;
}, 300);
watch(search, applySearch);

const { data, refresh } = await useFetch<AdminUserPage>('/api/admin/users', {
  query,
});
const { data: general } = await useFetch('/api/admin/general');

const pageCount = computed(() =>
  data.value
    ? Math.max(1, Math.ceil(data.value.total / data.value.pageSize))
    : 1
);

function isSelf(row: AdminUser) {
  return row.id === authStore.userData?.id;
}

const policy = computed(() => general.value?.userDeletePolicy ?? 'block');

// The button stays clickable; the dialog explains why deleting is not possible.
function deleteBlockedReason(row: AdminUser) {
  if (isSelf(row)) {
    return t('admin.users.delete.self');
  }
  if (row.clientCount > 0 && policy.value === 'block') {
    return t('admin.users.delete.blocked', {
      name: row.username,
      count: row.clientCount,
    });
  }
  return undefined;
}

function deleteDescription(row: AdminUser) {
  if (row.clientCount > 0) {
    return t('admin.users.delete.reassign', {
      name: row.username,
      count: row.clientCount,
    });
  }
  return t('admin.users.delete.description', { name: row.username });
}

const _setEnabled = useSubmit(
  ({ id, enabled }: { id: number; enabled: boolean }) =>
    $fetch(`/api/admin/users/${id}/enabled`, {
      method: 'post',
      body: { enabled },
    }),
  { revert: () => refresh() }
);

function setEnabled(row: AdminUser, enabled: boolean) {
  return _setEnabled({ id: row.id, enabled });
}

// A reset revokes the target's sessions. For the signed-in administrator that
// includes the current one, so drop local state and return to sign-in.
async function afterCredentialReset(row: AdminUser) {
  if (isSelf(row)) {
    authStore.userData = null;
    await navigateTo('/login');
    return;
  }
  await refresh();
}

// The fetcher returns its own target, so overlapping requests never share state.
const _resetTotp = useSubmit(
  async (row: AdminUser) => {
    await $fetch(`/api/admin/users/${row.id}/totp`, { method: 'delete' });
    return row;
  },
  {
    revert: async (success, target) => {
      if (success && target) {
        await afterCredentialReset(target);
      } else {
        await refresh();
      }
    },
  }
);

function resetTotp(row: AdminUser) {
  return _resetTotp(row);
}

const _remove = useSubmit(
  (id: number) => $fetch(`/api/admin/users/${id}`, { method: 'delete' }),
  { revert: () => refresh() }
);

function remove(row: AdminUser) {
  return _remove(row.id);
}
</script>
