import { get, getList, getRaw, postRaw, put } from './client'

// The optional `type` field is produced by the backend so the UI can pick the
// right input control (switch / number-input / text) without relying on
// hard-coded key lists that drift out of sync with the server.
export type SettingType = 'bool' | 'int' | 'string'

export interface SystemSetting {
  key: string
  value: string
  description: string
  type?: SettingType
  updated_at: string
}

export function listSystemSettings(params?: Record<string, unknown>) {
  return getList<SystemSetting>('/system/settings', params)
}

export function updateSystemSetting(key: string, value: string) {
  return put(`/system/settings/${key}`, { value })
}

/**
 * Licence status, as answered by GET /api/v1/system/license.
 *
 * A deployment without licence enforcement reports `enforcement: "disabled"`
 * and allows writes: that is a fact about the build, not an error. When
 * enforcement is on, `status` is the verified state and `reason` explains a
 * refusal in operator terms.
 */
export interface LicenseStatus {
  enforcement: 'enabled' | 'disabled'
  status: 'valid' | 'grace' | 'expired' | 'invalid' | 'unlicensed'
  allow_writes: boolean
  reason?: string
  edition?: string
  expires_at?: string
  bound_nodes?: number
}

export function getLicenseStatus() {
  return get<LicenseStatus>('/system/license')
}

/**
 * Install a licence document. The body is the signed document itself, which
 * the server verifies against its configured public key before writing it.
 */
export function installLicense(document: string) {
  return postRaw<unknown>('/system/license/install', document, {
    headers: { 'Content-Type': 'application/json' }
  })
}

/**
 * A diagnostics job, as answered by POST /api/v2/system/diagnostics.
 *
 * The JobResult contract forbids additional properties, so the observed facts
 * travel in the single free-form `summary` string rather than a details field.
 */
export interface DiagnosticsJob {
  id: string
  status: 'succeeded' | 'failed' | 'running'
  requestID: string
  createdAt: string
  updatedAt: string
  commitState: 'committed' | 'staged' | 'aborted'
  result?: { summary?: string }
}

export function postSystemDiagnostics() {
  // v2 mutations require an idempotency key. A fresh key per user action keeps
  // a retry from starting a second job while still allowing a new run.
  const key = `diag-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`
  return postRaw<DiagnosticsJob>('../v2/system/diagnostics', undefined, {
    headers: { 'Idempotency-Key': key }
  }).then((r) => r.data)
}

export function getJob(id: string) {
  return get<DiagnosticsJob>(`../v2/jobs/${id}`)
}

/**
 * A job, as the v2 job surface reports it. `status` is the lifecycle and
 * `commitState` says whether the change reached the data plane: a reconciling
 * job with commitState unknown has a durable request but no acknowledgement.
 */
export interface JobRecord {
  id: string
  status: string
  requestId: string
  createdAt: string
  updatedAt: string
  commitState: string
  result?: unknown
  problem?: unknown
}

export interface JobPage {
  items: JobRecord[]
  nextCursor: string | null
}

export async function listJobs(page = 1, pageSize = 20): Promise<JobPage> {
  // The v2 job surface answers the contract object directly (items/nextCursor),
  // not the v1 {code,data} envelope, so the body is read raw rather than through
  // the v1 unwrapper.
  const response = await getRaw<JobPage>('../v2/jobs', { params: { page, pageSize } })
  return response.data
}

// Runtime evidence is optional when talking to older or remote nodes.
export interface ResolverSettings {
  state?: string
  observedAt?: string
  anchors?: number
  enabled: boolean
  allowedCidrs: string[]
  dnssecValidation: boolean
  cacheEntries: number
  serveStale: boolean
  revision: string
}

export function getResolverSettings() {
  return getRaw<ResolverSettings>('../v2/dns/resolver').then(({data, headers}) => ({
    ...data, state: String(headers['x-goddi-resolver-state'] ?? 'unknown'),
    observedAt: headers['x-goddi-observed-at'] as string | undefined,
    anchors: headers['x-goddi-anchor-count'] == null ? undefined : Number(headers['x-goddi-anchor-count'])
  }))
}
