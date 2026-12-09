import { get, getList, postRaw, put } from './client'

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
