import type { GeoStatus } from "./routing"

export type NodeStatus = "online" | "degraded" | "offline" | "never" | "disabled"

export interface Overview {
  nodes: {
    total: number
    by_status: Record<NodeStatus, number>
    active_users: number
    nodes: { id: number; name: string; status: NodeStatus; active_users: number | null; online_users: number; traffic_today: number }[]
  }
  users: {
    total: number
    active_subscription: number
    trial: number
    banned: number
    new_today: number
    new_7d: number
    new_30d: number
    online: number
  }
  revenue: {
    yookassa: { today: number; days_7: number; days_30: number }
    manual: { today: number; days_7: number; days_30: number }
    by_plan_30d: { plan_id: number; name: string; count: number; amount_rub: number }[]
    refunded_30d: number
  }
  attention: { mismatch: number; stuck_pending: number; paid_while_banned: number; nodes_problem: number }
  services: ServiceInfo[]
  core: CoreInfo
}

export type ServiceRole = "bot" | "subs" | "cron" | "panel" | "monitor"

export interface ServiceInfo {
  cert_cn: string
  role: ServiceRole
  version: string
  uptime_sec: number
  cert_not_after: string | null
  telegram_conflict_at: string | null
  last_seen: string
  created_at: string
  alive: boolean
}

export interface CoreInfo {
  version: string
  cert_not_after: string | null
  ca_not_after: string | null
}

export interface UserRow {
  id: number
  telegram_id: number | null
  status: "active" | "banned"
  banned_at: string | null
  created_at: string
  plan: { id: number; name: string } | null
  paid_until: string | null
  traffic_used_bytes: number
  traffic_limit_bytes: number | null
  devices: number
  telegram_username: string | null
  telegram_name: string | null
  online_nodes: NodeRef[]
  last_seen: string | null
}

export interface NodeRef {
  id: number
  name: string
}

export interface OnlineIP {
  ip: string
  since: string
}

export interface Presence {
  online: boolean
  last_seen: string | null
  last_node: NodeRef | null
  now: { node_id: number; node_name: string; ips: OnlineIP[] }[]
}

export interface IPHistoryRow {
  node_id: number
  node_name: string
  ip: string
  first_seen: string
  last_seen: string
}

export interface NodeOnlineUser {
  user_id: number
  telegram_id: number | null
  telegram_username: string | null
  telegram_name: string | null
  ips: OnlineIP[]
}

export interface UsersPage {
  users: UserRow[]
  next_before: number | null
}

export interface User {
  id: number
  telegram_id: number | null
  sub_token: string
  status: "active" | "banned"
  banned_at: string | null
  ban_reason: string | null
  created_at: string
}

export type PeriodState = "current" | "queued" | "closed" | "expired" | string

export interface Period {
  id: number
  user_id: number
  plan_id: number
  starts_at: string
  expires_at: string
  canceled: boolean
  traffic_used_bytes: number
  traffic_exhausted: boolean
  main_idle: boolean
  pools: PoolUsage[]
  created_at: string
  plan_name: string
  state: PeriodState
  payment_id: string | null
}

export interface PoolUsage {
  pool_id: number
  name: string
  used_bytes: number
  bonus_bytes: number
  traffic_limit_bytes: number | null
  exhausted: boolean
}

export interface Device {
  id: number
  user_agent: string
  os: string
  model: string
  first_seen: string
  last_seen: string
}

export type PaymentStatus = "pending" | "succeeded" | "canceled" | "mismatch" | "rejected" | "refunded"

export interface Payment {
  id: number
  payment_id: string
  user_id: number
  plan_id: number
  amount_rub: number
  status: PaymentStatus
  source: "yookassa" | "manual" | string
  paid_at: string | null
  period_id: number | null
  note: string | null
  refunded_at: string | null
  created_at: string
  telegram_id: number | null
  plan_name: string
  confirmation_url?: string | null
}

export interface PaymentsPage {
  payments: Payment[]
  next_before: number | null
}

export interface TelegramInfo {
  username: string | null
  name: string
  updated_at: string
}

export interface UserCard {
  user: User
  telegram: TelegramInfo | null
  periods: Period[]
  devices: Device[]
  trial: { plan_id: number; period_id: number; granted_at: string } | null
  access: { plan_id: number; plan_name: string; source: string; granted_at: string; revoked_at: string | null }[]
  payments: Payment[]
  addresses: UserAddress[]
  dedicated_plan: boolean
  terms: { version: number; accepted_at: string } | null
  presence: Presence
}

export type AddressStatus = "ok" | "error" | "missing"

export interface NodeAddress {
  id: number
  node_id: number
  node_name: string
  ip: string
  status: AddressStatus
  error: string | null
  first_seen_at: string
  last_seen_at: string
  stale: boolean
  assignment: {
    user_id: number
    telegram_id: number | null
    telegram_username: string | null
    telegram_name: string | null
    source: "admin" | "purchase"
    note: string
    assigned_at: string
  } | null
  balancer_warning: boolean
  no_direct_warning: boolean
}

export interface UserAddress {
  address_id: number
  node_id: number
  node_name: string
  ip: string
  status: AddressStatus
  source: "admin" | "purchase"
  note: string
  assigned_at: string
  effective: boolean
  reason?:
    | "banned"
    | "no_period"
    | "node_not_in_plan"
    | "plan_without_dedicated_ip"
    | "traffic_exhausted"
    | "address_error"
    | "address_missing"
    | "address_stale"
    | "profile_no_direct"
}

export interface UserStats {
  period_id: number | null
  nodes: { node_id: number; name: string; today: number; days_7: number; days_30: number; period: number }[]
  inbounds: { node_id: number; node_name: string; tag: string; label: string; today: number; days_7: number; days_30: number; period: number }[]
}

export interface Node {
  id: number
  cert_cn: string
  name: string
  group_ids: number[]
  address: string
  users_version: number
  enabled: boolean
  config_error: string | null
  last_heartbeat: string | null
  agent_version: string | null
  xray_version: string | null
  active_users: number | null
  agent_uptime_sec: number | null
  xray_uptime_sec: number | null
  last_sync_at: string | null
  agent_per_inbound: boolean
  agent_xhttp: boolean
  agent_selfsteal: boolean
  agent_tcp_selfsteal: boolean
  tls_status: Record<string, CertStatus> | null
  status: NodeStatus
  inbounds: number
  online_users: number
  profile_id: number | null
  geo_status: Record<string, GeoStatus> | null
  routing_error: string | null
  created_at: string
}

export interface Inbound {
  id: number
  node_id: number
  tag: string
  port: number
  protocol: string
  transport: string
  security: string
  flow: string
  label: string
  reality?: {
    dest: string
    server_names: string[]
    short_ids: string[]
    fingerprint: string
    public_key: string
  }
  xhttp?: InboundXHTTP
  tls?: InboundTLS
  created_at: string
}

export type XHTTPExtra = Record<string, unknown>

export interface InboundXHTTP {
  path: string
  mode: string
  client_mode: string
  extra: XHTTPExtra
}

export interface InboundTLS {
  domain: string
  decoy: string
  address: string
  port: number
  sni: string
  host: string
  alpn: string[] | null
  fingerprint: string
}

export interface CertStatus {
  not_after?: string
  error?: string
}

export interface Group {
  id: number
  name: string
  node_ids: number[]
  inbound_ids: number[]
  created_at: string
}

export interface InboundRef {
  id: number
  node_id: number
  tag: string
  label: string
  port: number
  transport: string
  security: string
}

export interface PlanPool {
  id: number
  name: string
  traffic_limit_bytes: number | null
  inbound_ids: number[]
}

export interface Plan {
  id: number
  name: string
  price_rub: number
  period_days: number
  location_group_id: number | null
  device_limit: number | null
  on_sale: boolean
  hwid_required: boolean
  trial: boolean
  visibility: "public" | "private"
  dedicated_ip: boolean
  pools: PlanPool[]
  free_inbounds: number
  created_at: string
  active_users?: number
}

export interface UpDown {
  up: number
  down: number
}

export interface TopUser {
  user_id: number
  telegram_id: number | null
  telegram_username: string | null
  telegram_name: string | null
  bytes: number
}

export interface NodeTraffic {
  today: UpDown
  days_7: UpDown
  days_30: UpDown
  daily: (UpDown & { day: string })[]
  top: { today: TopUser[]; days_7: TopUser[]; days_30: TopUser[] }
  inbounds: { tag: string; label: string; days_30: UpDown }[]
}

export interface HelpButton {
  label: string
  url: string
}

export interface Settings {
  subs_title: string
  subs_support_url: string
  notify_traffic: boolean
  notify_expiry: boolean
  notify_trial: boolean
  terms_enabled: boolean
  terms_text: string
  terms_url: string
  terms_version: number
  channel_enabled: boolean
  channel_chat: string
  channel_url: string
  channel_text: string
  help_enabled: boolean
  help_text: string
  help_buttons: HelpButton[]
  updated_at: string
}

export interface Invite {
  id: number
  code: string
  plan_id: number
  max_uses: number | null
  uses: number
  expires_at: string | null
  revoked_at: string | null
  created_at: string
  link: string | null
}

export interface Access {
  plan_id: number
  user_id: number
  telegram_id: number | null
  source: "invite" | "admin" | string
  invite_id: number | null
  granted_at: string
  revoked_at: string | null
}

export interface AuditEntry {
  id: number
  at: string
  peer_cn: string
  operator: string
  method: string
  route: string
  path: string
  entity: string
  entity_id: string
  action: string
  details: Record<string, unknown> | null
}

export interface AuditPage {
  entries: AuditEntry[]
  next_before: number | null
}

export interface PaymentActionResult {
  status: PaymentStatus
  applied: boolean
  period_id?: number
  period_closed: boolean
  provider?: { found: boolean; status?: string; amount?: string; refunded?: string }
}
