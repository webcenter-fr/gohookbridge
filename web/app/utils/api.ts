export interface UserInfo {
  username: string
  roles: string[]
  channels: string[]
  permissions: string[]
}

export interface AuthMethods {
  local_enabled: boolean
  oidc_providers: { id: string; name: string }[]
}

export interface Channel {
  id: string
  description?: string
  created_by?: string
  // Secrets are never returned by the API; only their configured state is.
  webhook_secret_configured?: boolean
  allowed_ips?: string[]
  max_body_size?: number
  message_ttl_seconds?: number
  encryption_mode?: string
  encryption_key_configured?: boolean
  encryption_public_key?: string
  access_mode?: string
  access_tokens?: { id: string; name: string; scope: string; created_at: string }[]
}

export interface GlobalConfig {
  server: {
    max_body_size: number
    behind_reverse_proxy: boolean
    cors_origin: string
    footer: string
    trusted_proxy_cidrs?: string[]
    require_known_channels: boolean
    rate_limit_enabled: boolean
    rate_limit_requests: number
    rate_limit_window_seconds: number
    ban_enabled: boolean
    ban_max_unique_failures: number
    ban_window_seconds: number
    ban_duration_seconds: number
    login_throttle_attempts: number
    login_throttle_cooldown_seconds: number
  }
  defaults: {
    webhook_secret_configured?: boolean
    allowed_ips: string[]
    message_ttl_seconds: number
  }
}

export interface User {
  id: string
  username: string
  roles: string[]
  channels: string[]
}

export interface Role {
  name: string
  permissions: string[]
}

export interface Binding {
  user_id: string
  roles: string[]
  channels: string[]
}

export interface OIDCProvider {
  id: string
  name: string
  client_id: string
  client_secret: string
  issuer_url: string
  scopes: string[]
  groups_claim?: string
}

export interface RoleMapping {
  id: string
  type: string
  subject: string
  role: string
  channel_scope: string
}

export interface ChannelRoleMapping {
  id: string
  channel_id: string
  type: string
  subject: string
  role: string
}

export interface RaftMemberStatus {
  id: string
  address: string
  suffrage: string
}

export interface RaftKeyringStatus {
  enabled: boolean
  term: number
  applied_index: number
  digest?: string
  active_key_id?: string
  presentation_key_id?: string
  phase?: string
  key_count: number
  install_error?: string
  recovery_read_error?: string
}

export interface RaftDrainStatus {
  draining: boolean
  mode?: string
  last_error?: string
  removed: boolean
  tombstone_present: boolean
}

export interface RaftConfigView {
  available: boolean
  source?: string
  index: number
  self_present: boolean
  members: RaftMemberStatus[]
  error?: string
}

export interface RaftStatus {
  node_id: string
  cluster_id: string
  generation: number
  ready: boolean
  members: RaftMemberStatus[]
  last_index: number
  latest_config?: RaftConfigView
  committed_config?: RaftConfigView
  desired_replicas: number
  desired_generation: number
  last_desired_read_at?: string
  desired_read_error?: string
  leader_id?: string
  leader_address?: string
  applied_index: number
  committed_index: number
  keyring: RaftKeyringStatus
  drain: RaftDrainStatus
}

export interface BanEntry {
  ip: string
  until: string
  unique_failures: number
}

class ApiClient {
  private base = '/api'

  private async request<T>(path: string, options?: RequestInit): Promise<T> {
    const res = await fetch(`${this.base}${path}`, {
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
      ...options,
    })
    if (res.status === 401) {
      throw new Error('session expired — please sign in again')
    }
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }))
      throw new Error(body.error || `HTTP ${res.status}`)
    }
    if (res.status === 204) return undefined as T
    return res.json()
  }

  async getMe(): Promise<UserInfo> {
    return this.request<UserInfo>('/me')
  }

  async getAuthMethods(): Promise<AuthMethods> {
    return this.request<AuthMethods>('/auth/methods')
  }

  async login(username: string, password: string): Promise<void> {
    const res = await fetch(`${this.base}/auth/login`, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username, password }),
    })
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: 'Login failed' }))
      throw new Error(body.error || 'Login failed')
    }
  }

  async logout(): Promise<void> {
    await fetch(`${this.base}/auth/logout`, { method: 'POST', credentials: 'same-origin' })
  }

  async listChannels(): Promise<Channel[]> {
    return this.request<Channel[]>('/channels')
  }

  async getChannel(id: string): Promise<Channel> {
    return this.request<Channel>(`/channels/${id}`)
  }

  async createChannel(channel: Partial<Channel>): Promise<Channel> {
    return this.request<Channel>('/channels', { method: 'POST', body: JSON.stringify(channel) })
  }

  async updateChannel(id: string, channel: Partial<Channel>): Promise<Channel> {
    return this.request<Channel>(`/channels/${id}`, { method: 'PUT', body: JSON.stringify(channel) })
  }

  async deleteChannel(id: string): Promise<void> {
    return this.request<void>(`/channels/${id}`, { method: 'DELETE' })
  }

  async getGlobalConfig(): Promise<GlobalConfig> {
    return this.request<GlobalConfig>('/global')
  }

  async updateGlobalConfig(cfg: Partial<GlobalConfig>): Promise<GlobalConfig> {
    return this.request<GlobalConfig>('/global', { method: 'PUT', body: JSON.stringify(cfg) })
  }

  async listUsers(): Promise<User[]> {
    return this.request<User[]>('/users')
  }

  async getUser(id: string): Promise<User> {
    return this.request<User>(`/users/${id}`)
  }

  async createUser(user: { username: string; password: string; roles?: string[]; channels?: string[] }): Promise<User> {
    return this.request<User>('/users', { method: 'POST', body: JSON.stringify(user) })
  }

  async updateUser(id: string, user: Partial<User & { password: string }>): Promise<User> {
    return this.request<User>(`/users/${id}`, { method: 'PUT', body: JSON.stringify(user) })
  }

  async deleteUser(id: string): Promise<void> {
    return this.request<void>(`/users/${id}`, { method: 'DELETE' })
  }

  async listRoles(): Promise<Role[]> {
    return this.request<Role[]>('/rbac/roles')
  }

  async listBindings(): Promise<Binding[]> {
    return this.request<Binding[]>('/rbac/bindings')
  }

  async updateBinding(userID: string, binding: Partial<Binding>): Promise<Binding> {
    return this.request<Binding>(`/rbac/bindings/${userID}`, { method: 'PUT', body: JSON.stringify(binding) })
  }

  async listRoleMappings(): Promise<RoleMapping[]> {
    return this.request<RoleMapping[]>('/rbac/mappings')
  }

  async createRoleMapping(m: { type: string; subject: string; role: string; channel_scope?: string }): Promise<RoleMapping> {
    return this.request<RoleMapping>('/rbac/mappings', { method: 'POST', body: JSON.stringify(m) })
  }

  async deleteRoleMapping(id: string): Promise<void> {
    return this.request<void>(`/rbac/mappings/${id}`, { method: 'DELETE' })
  }

  async listChannelACL(channelId: string): Promise<ChannelRoleMapping[]> {
    return this.request<ChannelRoleMapping[]>(`/channels/${channelId}/acl`)
  }

  async addChannelACLEntry(channelId: string, entry: { type: string; subject: string; role: string }): Promise<ChannelRoleMapping> {
    return this.request<ChannelRoleMapping>(`/channels/${channelId}/acl`, { method: 'POST', body: JSON.stringify(entry) })
  }

  async deleteChannelACLEntry(channelId: string, entryId: string): Promise<void> {
    return this.request<void>(`/channels/${channelId}/acl/${entryId}`, { method: 'DELETE' })
  }

  async listOIDCProviders(): Promise<OIDCProvider[]> {
    return this.request<OIDCProvider[]>('/oidc/providers')
  }

  async getInternalAuth(): Promise<{ enabled: boolean }> {
    return this.request<{ enabled: boolean }>('/auth/internal')
  }

  async setInternalAuth(enabled: boolean): Promise<{ enabled: boolean }> {
    return this.request<{ enabled: boolean }>('/auth/internal', {
      method: 'PUT',
      body: JSON.stringify({ enabled }),
    })
  }

  async updateOIDCProvider(id: string, provider: Partial<OIDCProvider>): Promise<OIDCProvider> {
    return this.request<OIDCProvider>(`/oidc/providers/${id}`, { method: 'PUT', body: JSON.stringify(provider) })
  }

  async deleteOIDCProvider(id: string): Promise<void> {
    return this.request<void>(`/oidc/providers/${id}`, { method: 'DELETE' })
  }

  async sendTestPayload(channelId: string, payload: Record<string, any>): Promise<void> {
    await this.request<void>(`/send/${channelId}`, { method: 'POST', body: JSON.stringify(payload) })
  }

  async generateWebhookSecret(channelId: string): Promise<{ webhook_secret: string }> {
    return this.request<{ webhook_secret: string }>(`/channels/${channelId}/generate-secret`, { method: 'POST' })
  }

  async generateEncryptionKey(channelId: string, mode: string): Promise<{
    encryption_mode: string
    encryption_key?: string
    encryption_public_key?: string
  }> {
    return this.request(`/channels/${channelId}/generate-encryption-key`, { method: 'POST', body: JSON.stringify({ mode }) }) as unknown as Promise<{
      encryption_mode: string
      encryption_key?: string
      encryption_public_key?: string
    }>
  }

  async replayEvent(channelId: string, eventId: string): Promise<void> {
    await this.request<void>(`/channels/${channelId}/events/${eventId}/replay`, { method: 'POST' })
  }

  async createAccessToken(channelId: string, name: string, scope: string): Promise<{ token: string; id: string; name: string; scope: string; created_at: string }> {
    return this.request(`/channels/${channelId}/access-tokens`, { method: 'POST', body: JSON.stringify({ name, scope }) })
  }

  async listAccessTokens(channelId: string): Promise<{ access_mode: string; tokens: { id: string; name: string; scope: string; created_at: string }[] }> {
    return this.request(`/channels/${channelId}/access-tokens`)
  }

  async deleteAccessToken(channelId: string, tokenId: string): Promise<void> {
    return this.request<void>(`/channels/${channelId}/access-tokens/${tokenId}`, { method: 'DELETE' })
  }

  async updateAccessMode(channelId: string, mode: string): Promise<{ access_mode: string }> {
    return this.request(`/channels/${channelId}/access-mode`, { method: 'PUT', body: JSON.stringify({ access_mode: mode }) })
  }

  async getRaftStatus(): Promise<RaftStatus> {
    return this.request<RaftStatus>('/raft/status')
  }

  async listBans(): Promise<BanEntry[]> {
    return this.request<BanEntry[]>('/bans')
  }

  async unbanIP(ip: string): Promise<void> {
    return this.request<void>(`/bans/${ip}`, { method: 'DELETE' })
  }
}

export const api = new ApiClient()
