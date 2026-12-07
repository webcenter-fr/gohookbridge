import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mountSuspended } from '@nuxt/test-utils/runtime'
import RaftStatusView from '~/pages/admin/raft.vue'

const mockGetRaftStatus = vi.fn()

vi.mock('~/utils/api', () => ({
  api: {
    getRaftStatus: (...args: any[]) => mockGetRaftStatus(...args),
  },
}))

function baseStatus(overrides: Record<string, any> = {}) {
  return {
    node_id: 'gohookbridge-server-0',
    cluster_id: 'cluster-a',
    generation: 4,
    ready: true,
    members: [
      { id: 'gohookbridge-server-0', address: 'server-0.headless:6001', suffrage: 'Voter' },
      { id: 'gohookbridge-server-1', address: 'server-1.headless:6001', suffrage: 'Voter' },
    ],
    desired_replicas: 3,
    desired_generation: 12,
    leader_id: 'gohookbridge-server-0',
    leader_address: 'server-0.headless:6001',
    applied_index: 100,
    committed_index: 101,
    last_index: 101,
    latest_config: {
      available: true,
      source: 'get_configuration',
      index: 0,
      self_present: true,
      members: [
        { id: 'gohookbridge-server-0', address: 'server-0.headless:6001', suffrage: 'Voter' },
        { id: 'gohookbridge-server-1', address: 'server-1.headless:6001', suffrage: 'Voter' },
      ],
    },
    committed_config: {
      available: true,
      source: 'log_store',
      index: 99,
      self_present: true,
      members: [
        { id: 'gohookbridge-server-0', address: 'server-0.headless:6001', suffrage: 'Voter' },
        { id: 'gohookbridge-server-1', address: 'server-1.headless:6001', suffrage: 'Voter' },
      ],
    },
    keyring: {
      enabled: true,
      term: 2,
      applied_index: 100,
      digest: 'abc123',
      active_key_id: 'k1',
      presentation_key_id: 'k2',
      phase: 'staged',
      key_count: 2,
    },
    drain: { draining: false, removed: false, tombstone_present: false },
    ...overrides,
  }
}

describe('RaftStatusView', () => {
  beforeEach(() => {
    mockGetRaftStatus.mockReset()
  })

  it('renders identity, membership, leader, and keyring', async () => {
    mockGetRaftStatus.mockResolvedValue(baseStatus())
    const wrapper = await mountSuspended(RaftStatusView)

    expect(wrapper.text()).toContain('gohookbridge-server-0')
    expect(wrapper.text()).toContain('cluster-a')
    expect(wrapper.text()).toContain('gohookbridge-server-1')
    expect(wrapper.text()).toContain('Desired replicas: 3')
    expect(wrapper.text()).toContain('staged')
    expect(wrapper.text()).toContain('abc123')
    expect(mockGetRaftStatus).toHaveBeenCalled()
    wrapper.unmount()
  })

  it('renders the error state', async () => {
    mockGetRaftStatus.mockRejectedValue(new Error('raft status unavailable'))
    const wrapper = await mountSuspended(RaftStatusView)

    expect(wrapper.text()).toContain('Status unavailable')
    expect(wrapper.text()).toContain('raft status unavailable')
    wrapper.unmount()
  })

  it('renders an empty membership list without crashing', async () => {
    mockGetRaftStatus.mockResolvedValue(baseStatus({ members: [] }))
    const wrapper = await mountSuspended(RaftStatusView)

    expect(wrapper.text()).toContain('No members')
    wrapper.unmount()
  })

  it('renders the unknown sentinel instead of -1 desired replicas', async () => {
    mockGetRaftStatus.mockResolvedValue(baseStatus({ desired_replicas: -1, members: [] }))
    const wrapper = await mountSuspended(RaftStatusView)

    expect(wrapper.text()).toContain('Desired replicas: unknown')
    expect(wrapper.text()).not.toContain('Desired replicas: -1')
    wrapper.unmount()
  })

  it('renders ACTIVE_DUAL and drain state', async () => {
    mockGetRaftStatus.mockResolvedValue(baseStatus({
      keyring: {
        enabled: true,
        term: 3,
        applied_index: 110,
        active_key_id: 'k2',
        presentation_key_id: 'k2',
        phase: 'active-dual',
        key_count: 2,
      },
      drain: { draining: true, mode: 'scale-down', removed: true, tombstone_present: true },
    }))
    const wrapper = await mountSuspended(RaftStatusView)

    expect(wrapper.text()).toContain('active-dual')
    expect(wrapper.text()).toContain('draining')
    expect(wrapper.text()).toContain('scale-down')
    expect(wrapper.text()).toContain('Tombstone: present')
    wrapper.unmount()
  })

  it('renders the latest and committed configuration views', async () => {
    mockGetRaftStatus.mockResolvedValue(baseStatus({
      committed_config: {
        available: false,
        source: 'log_store',
        index: 0,
        self_present: false,
        members: [],
        error: 'no configuration entry in retained logs',
      },
    }))
    const wrapper = await mountSuspended(RaftStatusView)

    expect(wrapper.text()).toContain('self present')
    expect(wrapper.text()).toContain('committed configuration unavailable')
    expect(wrapper.text()).toContain('no configuration entry in retained logs')
    wrapper.unmount()
  })

  it('renders disabled keyring for manual certificates', async () => {
    mockGetRaftStatus.mockResolvedValue(baseStatus({
      keyring: { enabled: false, term: 0, applied_index: 0, key_count: 0 },
    }))
    const wrapper = await mountSuspended(RaftStatusView)

    expect(wrapper.text()).toContain('Keyring disabled')
    wrapper.unmount()
  })
})
