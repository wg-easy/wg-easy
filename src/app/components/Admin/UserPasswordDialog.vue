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
    <template #title>{{ $t('admin.users.password.title') }}</template>
    <template #description>
      <div class="flex flex-col gap-2">
        <p>
          <i18n-t keypath="admin.users.password.description">
            <template #name>
              <strong>{{ user.username }}</strong>
            </template>
          </i18n-t>
        </p>
        <FormPasswordField
          id="reset-new-password"
          v-model="newPassword"
          :label="$t('common.fields.newPassword')"
          autocomplete="new-password"
        />
        <FormPasswordField
          id="reset-confirm-password"
          v-model="confirmPassword"
          :label="$t('common.fields.confirmPassword')"
          autocomplete="new-password"
        />
        <p class="text-xs" :class="invalidHint ? 'text-accent' : 'text-subtle'">
          {{ $t('admin.users.passwordMinLength', { min: MIN_PASSWORD }) }}
        </p>
      </div>
    </template>
    <template #actions>
      <DialogClose as-child>
        <BaseSecondaryButton>
          {{ $t('common.actions.cancel') }}
        </BaseSecondaryButton>
      </DialogClose>
      <BasePrimaryButton :disabled="!canSubmit" @click="submit">
        {{ $t('common.actions.save') }}
      </BasePrimaryButton>
    </template>
  </BaseDialog>
</template>

<script lang="ts" setup>
import type { AdminUser } from '#shared/contracts/identity';
import { $fetch } from '#imports';

const props = defineProps<{
  triggerClass?: string;
  triggerLabel?: string;
  user: AdminUser;
}>();
const emit = defineEmits<{ saved: [] }>();

// Keep in sync with the `password` rule in shared/contracts/user.ts.
const MIN_PASSWORD = 12;

const open = ref(false);
const newPassword = ref('');
const confirmPassword = ref('');

const mismatch = computed(
  () => !!confirmPassword.value && newPassword.value !== confirmPassword.value
);
const invalidHint = computed(
  () =>
    (!!newPassword.value && newPassword.value.length < MIN_PASSWORD) ||
    mismatch.value
);
const canSubmit = computed(
  () =>
    newPassword.value.length >= MIN_PASSWORD &&
    newPassword.value === confirmPassword.value
);

function resetOnOpen(open: boolean) {
  if (open) {
    newPassword.value = '';
    confirmPassword.value = '';
  }
}

const _submit = useSubmit(
  () =>
    $fetch(`/api/admin/users/${props.user.id}/password`, {
      method: 'post',
      body: {
        newPassword: newPassword.value,
        confirmPassword: confirmPassword.value,
      },
    }),
  {
    revert: async (success) => {
      if (success) {
        open.value = false;
        emit('saved');
      }
    },
  }
);

function submit() {
  return _submit(undefined);
}
</script>
