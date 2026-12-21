<template>
  <BaseDialog
    v-model:open="open"
    :trigger-class="triggerClass"
    :trigger-label="triggerLabel"
    @update:open="resetOnOpen"
  >
    <template #trigger>
      <slot />
    </template>
    <template #title>
      {{ user ? $t('admin.users.edit.title') : $t('admin.users.create.title') }}
    </template>
    <template #description>
      <div class="flex flex-col gap-2">
        <FormTextField
          id="user-username"
          v-model="username"
          :label="$t('common.fields.username')"
          :disabled="!!user"
          autocomplete="off"
        />
        <FormTextField
          id="user-name"
          v-model="name"
          :label="$t('common.fields.name')"
          autocomplete="off"
        />
        <FormNullTextField
          id="user-email"
          v-model="email"
          :label="$t('common.fields.email')"
          autocomplete="off"
        />
        <FormLabel for="user-role">
          {{ $t('admin.users.role.label') }}
        </FormLabel>
        <BaseSelect
          id="user-role"
          v-model="role"
          :label="$t('admin.users.role.label')"
          :options="roleOptions"
          :show-value="false"
          :disabled="isSelf"
        />
        <template v-if="!user">
          <FormPasswordField
            id="user-password"
            v-model="password"
            :label="$t('common.fields.password')"
            autocomplete="new-password"
          />
          <p
            class="text-xs"
            :class="passwordTooShort ? 'text-accent' : 'text-subtle'"
          >
            {{ $t('admin.users.passwordMinLength', { min: MIN_PASSWORD }) }}
          </p>
          <p class="text-xs text-subtle">
            {{ $t('admin.users.create.passwordHint') }}
          </p>
        </template>
      </div>
    </template>
    <template #actions>
      <DialogClose as-child>
        <BaseSecondaryButton>
          {{ $t('common.actions.cancel') }}
        </BaseSecondaryButton>
      </DialogClose>
      <BasePrimaryButton :disabled="!canSubmit || pending" @click="submit">
        {{ user ? $t('common.actions.save') : $t('common.actions.create') }}
      </BasePrimaryButton>
    </template>
  </BaseDialog>
</template>

<script lang="ts" setup>
import type { AdminUser } from '#shared/contracts/identity';
import { roles } from '#shared/utils/permissions';
import { $fetch } from '#imports';

const props = defineProps<{
  triggerClass?: string;
  triggerLabel?: string;
  user?: AdminUser;
}>();
const emit = defineEmits<{ saved: [] }>();

const { t } = useI18n();
const authStore = useAuthStore();

// Keep in sync with the `password` rule in shared/contracts/user.ts.
const MIN_PASSWORD = 12;

const open = ref(false);
// Synchronous in-flight guard, plus a counter identifying the current opening.
let inFlight = false;
const pending = ref(false);
let openingId = 0;
let submittedOpening = 0;
const username = ref('');
const name = ref('');
const email = ref<string | null>(null);
const role = ref<number>(roles.CLIENT);
const password = ref('');

const roleOptions = computed(() => [
  { value: roles.ADMIN as number, label: t('admin.users.role.admin') },
  { value: roles.CLIENT as number, label: t('admin.users.role.user') },
]);

const isSelf = computed(() => props.user?.id === authStore.userData?.id);

const passwordTooShort = computed(
  () => !!password.value && password.value.length < MIN_PASSWORD
);

const canSubmit = computed(
  () =>
    !!username.value.trim() &&
    !!name.value.trim() &&
    !passwordTooShort.value &&
    (!!props.user || !!password.value || !!email.value)
);

function resetOnOpen(open: boolean) {
  openingId++;
  if (!open) {
    return;
  }
  username.value = props.user?.username ?? '';
  name.value = props.user?.name ?? '';
  email.value = props.user?.email ?? null;
  role.value = props.user?.role ?? roles.CLIENT;
  password.value = '';
}

const _submit = useSubmit(
  () =>
    props.user
      ? $fetch(`/api/admin/users/${props.user.id}`, {
          method: 'post',
          body: { name: name.value, email: email.value, role: role.value },
        })
      : $fetch('/api/admin/users', {
          method: 'post',
          body: {
            username: username.value,
            name: name.value,
            email: email.value,
            role: role.value,
            password: password.value || null,
          },
        }),
  {
    revert: async (success) => {
      // Stay open on failure so the input is kept and the error toast is readable.
      if (success) {
        // Close only if the dialog was not closed and reopened meanwhile.
        if (submittedOpening === openingId) {
          open.value = false;
        }
        emit('saved');
      }
    },
  }
);

async function submit() {
  if (inFlight) {
    return;
  }
  inFlight = true;
  pending.value = true;
  submittedOpening = openingId;
  try {
    await _submit(undefined);
  } finally {
    inFlight = false;
    pending.value = false;
  }
}
</script>
