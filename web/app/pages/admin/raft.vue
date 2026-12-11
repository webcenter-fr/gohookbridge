<template>
  <div class="flex flex-col gap-4">
    <div class="flex items-center justify-between">
      <h3 class="text-lg font-semibold m-0">Raft status</h3>
      <UButton size="sm" variant="ghost" color="neutral" :loading="loading" @click="fetchStatus">Refresh</UButton>
    </div>

    <UAlert v-if="error" color="error" variant="soft" title="Status unavailable" :description="error" />
    <div v-if="loading && !status" class="py-8 text-(--ui-text-muted)">Loading Raft status…</div>

    <template v-if="status">
      <UCard>
        <template #header><span class="font-semibold">Identity</span></template>
        <dl class="grid grid-cols-1 sm:grid-cols-2 gap-3 m-0">
          <div><dt class="text-(--ui-text-muted)">Node</dt><dd class="m-0 font-mono">{{ status.node_id }}</dd></div>
          <div><dt class="text-(--ui-text-muted)">Cluster</dt><dd class="m-0 font-mono">{{ status.cluster_id || 'unknown' }}</dd></div>
          <div><dt class="text-(--ui-text-muted)">Generation</dt><dd class="m-0">{{ status.generation }}</dd></div>
          <div>
            <dt class="text-(--ui-text-muted)">Ready</dt>
            <dd class="m-0">
              <UBadge :color="status.ready ? 'success' : 'error'" size="sm">{{ status.ready ? 'ready' : 'not ready' }}</UBadge>
            </dd>
          </div>
        </dl>
      </UCard>

      <UCard>
        <template #header><span class="font-semibold">Membership</span></template>
        <p class="mt-0 text-(--ui-text-muted)">
          Desired replicas: {{ status.desired_replicas >= 0 ? status.desired_replicas : 'unknown' }}
          <span v-if="status.desired_generation"> · desired generation {{ status.desired_generation }}</span>
        </p>
        <p v-if="status.desired_read_error" class="text-(--ui-color-error-500)">
          Desired read error: {{ status.desired_read_error }}
        </p>
        <div v-if="status.members.length === 0" class="py-4 text-(--ui-text-muted)">No members</div>
        <ul v-else class="divide-y divide-(--ui-border) m-0 p-0 list-none">
          <li v-for="member in status.members" :key="member.id" class="py-2 flex flex-wrap items-center gap-2">
            <span class="font-mono">{{ member.id }}</span>
            <span class="text-(--ui-text-muted) font-mono text-sm">{{ member.address }}</span>
            <UBadge size="sm" color="neutral">{{ member.suffrage }}</UBadge>
          </li>
        </ul>
      </UCard>

      <UCard>
        <template #header><span class="font-semibold">Leader and indexes</span></template>
        <dl class="grid grid-cols-1 sm:grid-cols-2 gap-3 m-0">
          <div><dt class="text-(--ui-text-muted)">Leader</dt><dd class="m-0 font-mono">{{ status.leader_id || 'unknown' }}</dd></div>
          <div><dt class="text-(--ui-text-muted)">Leader address</dt><dd class="m-0 font-mono">{{ status.leader_address || 'unknown' }}</dd></div>
          <div><dt class="text-(--ui-text-muted)">Applied index</dt><dd class="m-0">{{ status.applied_index }}</dd></div>
          <div><dt class="text-(--ui-text-muted)">Committed index</dt><dd class="m-0">{{ status.committed_index }}</dd></div>
          <div><dt class="text-(--ui-text-muted)">Last log index</dt><dd class="m-0">{{ status.last_index }}</dd></div>
        </dl>
        <p class="mt-3 mb-0 text-(--ui-text-muted)">
          Latest configuration (hashicorp/raft <code>GetConfiguration</code>, possibly uncommitted):
          {{ status.latest_config?.self_present ? 'self present' : 'self absent' }}
          <span v-if="status.committed_config?.available">
            · committed configuration at index {{ status.committed_config.index }}:
            {{ status.committed_config.self_present ? 'self present' : 'self absent' }}
          </span>
          <span v-else>
            · committed configuration unavailable: {{ status.committed_config?.error || 'unknown' }}
          </span>
        </p>
      </UCard>

      <UCard>
        <template #header><span class="font-semibold">Keyring</span></template>
        <div v-if="!status.keyring.enabled" class="text-(--ui-text-muted)">Keyring disabled (manual certificates)</div>
        <template v-else>
          <dl class="grid grid-cols-1 sm:grid-cols-2 gap-3 m-0">
            <div><dt class="text-(--ui-text-muted)">Phase</dt><dd class="m-0">{{ status.keyring.phase || 'stable' }}</dd></div>
            <div><dt class="text-(--ui-text-muted)">Term</dt><dd class="m-0">{{ status.keyring.term }}</dd></div>
            <div><dt class="text-(--ui-text-muted)">Keys</dt><dd class="m-0">{{ status.keyring.key_count }}</dd></div>
            <div><dt class="text-(--ui-text-muted)">Active key</dt><dd class="m-0 font-mono">{{ status.keyring.active_key_id || 'none' }}</dd></div>
            <div><dt class="text-(--ui-text-muted)">Presentation key</dt><dd class="m-0 font-mono">{{ status.keyring.presentation_key_id || 'none' }}</dd></div>
            <div><dt class="text-(--ui-text-muted)">Digest</dt><dd class="m-0 font-mono break-all">{{ status.keyring.digest || 'none' }}</dd></div>
          </dl>
          <p v-if="status.keyring.install_error" class="text-(--ui-color-error-500)">Install error: {{ status.keyring.install_error }}</p>
          <p v-if="status.keyring.recovery_read_error" class="text-(--ui-color-error-500)">Recovery read error: {{ status.keyring.recovery_read_error }}</p>
        </template>
      </UCard>

      <UCard>
        <template #header><span class="font-semibold">Drain</span></template>
        <p class="m-0">
          <UBadge size="sm" :color="status.drain.draining ? 'warning' : 'success'">
            {{ status.drain.draining ? 'draining' : 'serving' }}
          </UBadge>
          <span v-if="status.drain.mode" class="ml-2">mode: {{ status.drain.mode }}</span>
        </p>
        <p class="mt-2 mb-0 text-(--ui-text-muted)">
          Removed: {{ status.drain.removed ? 'yes' : 'no' }} · Tombstone: {{ status.drain.tombstone_present ? 'present' : 'absent' }}
        </p>
        <p v-if="status.drain.last_error" class="text-(--ui-color-error-500)">Drain error: {{ status.drain.last_error }}</p>
      </UCard>
    </template>
  </div>
</template>

<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import { api, type RaftStatus } from '~/utils/api'

definePageMeta({ middleware: 'admin' })

const status = ref<RaftStatus | null>(null)
const loading = ref(true)
const error = ref('')
let timer: ReturnType<typeof setInterval> | null = null

async function fetchStatus() {
  loading.value = true
  try {
    status.value = await api.getRaftStatus()
    error.value = ''
  } catch (e: any) {
    error.value = e.message || 'Failed to load Raft status'
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  fetchStatus()
  timer = setInterval(fetchStatus, 15_000)
})

onUnmounted(() => {
  if (timer) clearInterval(timer)
  timer = null
})
</script>
