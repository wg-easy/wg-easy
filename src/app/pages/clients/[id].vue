<template>
  <main v-if="data">
    <Panel>
      <NuxtLink
        to="/"
        class="mb-6 inline-flex items-center gap-2 text-xs text-muted hover:text-foreground"
      >
        <CircleArrowLeftIcon class="size-4" />
        {{ $t('clients.title') }}
      </NuxtLink>
      <PanelHead>
        <PanelHeadTitle>
          {{ data.name }}
        </PanelHeadTitle>
      </PanelHead>
      <PanelBody>
        <FormElement class="settings-grid space-y-0" @submit.prevent="submit">
          <FormGroup>
            <FormHeading>
              {{ $t('common.form.sections.general') }}
            </FormHeading>
            <FormTextField
              id="name"
              v-model="data.name"
              :label="$t('common.fields.name')"
            />
            <FormSwitchField
              id="enabled"
              v-model="data.enabled"
              :label="$t('clients.status.enabled')"
            />
            <FormDateField
              id="expiresAt"
              v-model="data.expiresAtInstant"
              :disabled="!canEditAccess"
              :description="$t('clients.fields.expiresAt.description')"
              :label="$t('clients.fields.expiresAt.label')"
              @update:model-value="data.expiresAt = $event ?? null"
            />
          </FormGroup>
          <FormGroup>
            <FormHeading>{{ $t('clients.keys.title') }}</FormHeading>
            <FormLabel for="publicKey">
              {{ $t('clients.keys.publicKey') }}
            </FormLabel>
            <span
              id="publicKey"
              class="min-w-0 self-center font-mono text-sm break-all select-all"
            >
              {{ data.publicKey }}
            </span>
            <FormInfoField
              id="preSharedKey"
              :label="$t('clients.keys.preSharedKey')"
              :data="
                data.hasPreSharedKey
                  ? $t('clients.keys.preSharedKeySet')
                  : $t('clients.keys.preSharedKeyNone')
              "
            />
          </FormGroup>
          <FormGroup>
            <FormHeading>{{ $t('clients.fields.address.label') }}</FormHeading>
            <FormTextField
              id="ipv4Address"
              v-model="data.ipv4Address"
              :disabled="!canEditAccess"
              label="IPv4"
            />
            <FormTextField
              id="ipv6Address"
              v-model="data.ipv6Address"
              :disabled="!canEditAccess"
              label="IPv6"
            />
            <FormInfoField
              id="endpoint"
              :data="
                data.statsAvailable
                  ? (data.endpoint ?? $t('clients.status.notConnected'))
                  : $t('clients.status.unavailable')
              "
              :label="$t('clients.fields.endpoint.label')"
              :description="$t('clients.fields.endpoint.description')"
            />
            <FormNullTextField
              v-if="canEditAccess"
              id="serverEndpoint"
              v-model="data.serverEndpoint"
              :label="$t('clients.fields.serverEndpoint.label')"
              :description="$t('clients.fields.serverEndpoint.description')"
            />
          </FormGroup>
          <FormGroup>
            <FormHeading
              :description="$t('clients.fields.allowedIps.description')"
            >
              {{ $t('wireguard.fields.allowedIps') }}
            </FormHeading>
            <FormNullArrayField
              v-model="data.allowedIps"
              name="allowedIps"
              :disabled="!canEditAccess && !data.firewallIps?.length"
            />
          </FormGroup>
          <FormGroup>
            <FormHeading
              :description="$t('clients.fields.serverAllowedIps.description')"
            >
              {{ $t('clients.fields.serverAllowedIps.label') }}
            </FormHeading>
            <FormArrayField
              v-model="data.serverAllowedIps"
              :disabled="!canEditAccess"
              name="serverAllowedIps"
            />
          </FormGroup>
          <FormGroup
            v-if="
              globalStore.information?.firewallEnabled ||
              savedClient?.firewallIps?.length
            "
          >
            <FormHeading
              :description="$t('clients.fields.firewallIps.description')"
            >
              {{ $t('clients.fields.firewallIps.label') }}
            </FormHeading>
            <FormNullArrayField
              v-model="data.firewallIps"
              name="firewallIps"
              :disabled="!canEditAccess"
            />
          </FormGroup>
          <FormGroup>
            <FormHeading :description="$t('clients.fields.dns.description')">
              {{ $t('wireguard.fields.dns') }}
            </FormHeading>
            <FormNullArrayField v-model="data.dns" name="dns" />
          </FormGroup>
          <FormGroup>
            <FormHeading>{{ $t('common.form.sections.advanced') }}</FormHeading>
            <FormNullNumberField
              id="mtu"
              v-model="data.mtu"
              :description="$t('clients.fields.mtu.description')"
              :label="$t('wireguard.fields.mtu')"
            />
            <FormNumberField
              id="persistentKeepalive"
              v-model="data.persistentKeepalive"
              :min="0"
              :description="
                $t('clients.fields.persistentKeepalive.description')
              "
              :label="$t('wireguard.fields.persistentKeepalive')"
            />
          </FormGroup>
          <FormGroup v-if="globalStore.information?.isAwg">
            <FormHeading>{{ $t('wireguard.obfuscation.title') }}</FormHeading>

            <FormNullNumberField
              id="jC"
              v-model="data.jC"
              :saved-value="savedClient?.jC"
              :label="$t('wireguard.obfuscation.jC.label')"
              :description="$t('wireguard.obfuscation.jC.description')"
            />
            <FormNullNumberField
              id="Jmin"
              v-model="data.jMin"
              :saved-value="savedClient?.jMin"
              :label="$t('wireguard.obfuscation.jMin.label')"
              :description="$t('wireguard.obfuscation.jMin.description')"
            />
            <FormNullNumberField
              id="Jmax"
              v-model="data.jMax"
              :saved-value="savedClient?.jMax"
              :label="$t('wireguard.obfuscation.jMax.label')"
              :description="$t('wireguard.obfuscation.jMax.description')"
            />

            <div class="col-span-full text-sm">
              * {{ $t('wireguard.obfuscation.mtuNote') }}
            </div>

            <FormNullTextField
              id="i1"
              v-model="data.i1"
              :label="$t('wireguard.obfuscation.i1.label')"
              :description="$t('wireguard.obfuscation.i1.description')"
            />
            <FormNullTextField
              id="i2"
              v-model="data.i2"
              :label="$t('wireguard.obfuscation.i2.label')"
              :description="$t('wireguard.obfuscation.i2.description')"
            />
            <FormNullTextField
              id="i3"
              v-model="data.i3"
              :label="$t('wireguard.obfuscation.i3.label')"
              :description="$t('wireguard.obfuscation.i3.description')"
            />
            <FormNullTextField
              id="i4"
              v-model="data.i4"
              :label="$t('wireguard.obfuscation.i4.label')"
              :description="$t('wireguard.obfuscation.i4.description')"
            />
            <FormNullTextField
              id="i5"
              v-model="data.i5"
              :label="$t('wireguard.obfuscation.i5.label')"
              :description="$t('wireguard.obfuscation.i5.description')"
            />

            <div class="col-span-full text-sm">
              {{ $t('wireguard.obfuscation.rangeNote') }}
            </div>

            <FormNullTextField
              id="contentPaddingAddition"
              v-model="data.contentPaddingAddition"
              :label="$t('wireguard.obfuscation.contentPaddingAddition.label')"
              :description="
                $t('wireguard.obfuscation.contentPaddingAddition.description')
              "
            />
            <FormNullTextField
              id="rekeyAfterTime"
              v-model="data.rekeyAfterTime"
              :label="$t('wireguard.obfuscation.rekeyAfterTime.label')"
              :description="
                $t('wireguard.obfuscation.rekeyAfterTime.description')
              "
            />
            <FormNullTextField
              id="rekeyTimeout"
              v-model="data.rekeyTimeout"
              :label="$t('wireguard.obfuscation.rekeyTimeout.label')"
              :description="
                $t('wireguard.obfuscation.rekeyTimeout.description')
              "
            />
            <FormNullTextField
              id="rejectAfterTime"
              v-model="data.rejectAfterTime"
              :label="$t('wireguard.obfuscation.rejectAfterTime.label')"
              :description="
                $t('wireguard.obfuscation.rejectAfterTime.description')
              "
            />
            <FormNullTextField
              id="keepaliveTimeout"
              v-model="data.keepaliveTimeout"
              :label="$t('wireguard.obfuscation.keepaliveTimeout.label')"
              :description="
                $t('wireguard.obfuscation.keepaliveTimeout.description')
              "
            />
            <FormNullTextField
              id="maxHandshakeAttempts"
              v-model="data.maxHandshakeAttempts"
              :label="$t('wireguard.obfuscation.maxHandshakeAttempts.label')"
              :description="
                $t('wireguard.obfuscation.maxHandshakeAttempts.description')
              "
            />
            <FormNullSwitchField
              id="disableCookies"
              v-model="data.disableCookies"
              :label="$t('wireguard.obfuscation.disableCookies.label')"
              :description="
                $t('wireguard.obfuscation.disableCookies.description')
              "
            />
          </FormGroup>
          <FormGroup>
            <FormHeading :description="$t('clients.hooks.description')">
              {{ $t('clients.hooks.title') }}
            </FormHeading>
            <FormTextArea
              id="PreUp"
              v-model="data.preUp"
              :description="$t('clients.hooks.fieldDescription')"
              :label="$t('wireguard.hooks.preUp')"
            />
            <FormTextArea
              id="PostUp"
              v-model="data.postUp"
              :description="$t('clients.hooks.fieldDescription')"
              :label="$t('wireguard.hooks.postUp')"
            />
            <FormTextArea
              id="PreDown"
              v-model="data.preDown"
              :description="$t('clients.hooks.fieldDescription')"
              :label="$t('wireguard.hooks.preDown')"
            />
            <FormTextArea
              id="PostDown"
              v-model="data.postDown"
              :description="$t('clients.hooks.fieldDescription')"
              :label="$t('wireguard.hooks.postDown')"
            />
          </FormGroup>
          <FormSaveControls class="col-span-full" @revert="revert" />
        </FormElement>
        <FormGroup class="mt-6">
          <FormHeading>{{ $t('common.form.actions') }}</FormHeading>
          <div
            class="col-span-full flex flex-col gap-3 sm:flex-row sm:flex-wrap"
          >
            <ClientsConfigDialog :client="data" />
            <ClientsKeyActions :client="data" :refresh="refreshKeys" />
            <ClientsDeleteDialog
              :client-name="data.name"
              @delete="deleteClient"
            >
              <BaseSecondaryButton as="span" class="ui-button-danger w-full">
                {{ $t('common.actions.delete') }}
              </BaseSecondaryButton>
            </ClientsDeleteDialog>
          </div>
        </FormGroup>
      </PanelBody>
    </Panel>
  </main>
</template>

<script lang="ts" setup>
import { CircleArrowLeftIcon } from '@lucide/vue';

import { $fetch } from '#imports';

const globalStore = useGlobalStore();
const authStore = useAuthStore();
const canEditAccess = computed(
  () => authStore.userData && hasPermissions(authStore.userData, 'admin', 'any')
);

const route = useRoute();
const id = Number(route.params.id);

const { data: savedClient, refresh } = await useFetch(`/api/client/${id}`, {
  method: 'get',
});
function savedForm() {
  return savedClient.value && { ...savedClient.value };
}
const data = ref(savedForm());

async function refreshKeys() {
  await refresh();
  if (data.value && savedClient.value) {
    data.value.publicKey = savedClient.value.publicKey;
    data.value.hasPrivateKey = savedClient.value.hasPrivateKey;
    data.value.hasPreSharedKey = savedClient.value.hasPreSharedKey;
    data.value.endpoint = savedClient.value.endpoint;
    data.value.statsAvailable = savedClient.value.statsAvailable;
  }
}

const _submit = useSubmit(
  (data) =>
    $fetch(`/api/client/${id}`, {
      method: 'post',
      body: data,
    }),
  {
    revert: async (success) => {
      if (success) {
        await navigateTo('/');
      } else {
        await revert();
      }
    },
  }
);

function submit() {
  return _submit(data.value);
}

async function revert() {
  await refresh();
  data.value = savedForm();
}

const _deleteClient = useSubmit(
  (data) =>
    $fetch(`/api/client/${id}`, {
      method: 'delete',
      body: data,
    }),
  {
    revert: async () => {
      await navigateTo('/');
    },
  }
);

function deleteClient() {
  return _deleteClient(undefined);
}
</script>
