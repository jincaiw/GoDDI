import { getRaw } from './client'

// Data-plane projection status. This is the console's view of how far the
// control plane's committed facts have reached the planes that serve packets.
// A non-zero pending count is a real, observable lag: a record may be in the
// database but not yet answering, so an operator must be able to see it.

export type DataPlaneLevel = 'ok' | 'degraded' | 'failing'

/**
 * Pending counts keyed by queue name.
 *
 * The names come from the data plane, not from a fixed list here: the detail
 * payload, the Prometheus sample and the quota bounds all describe the same
 * set, so a queue added on the server must appear without a client change.
 */
export type DataPlanePending = Record<string, number>

/**
 * The numbers behind a plane's level.
 *
 * The server omits `details` entirely for a plane that has no runner, and
 * omits `last_success` until a push has succeeded once. Both are optional
 * here so the page can say "not reported" instead of rendering a zero that
 * looks like a healthy measurement.
 */
export interface DataPlaneDetails {
  control_reachable: boolean
  pending: DataPlanePending
  held_leases: number
  refused_rows: number
  probed_at?: string
  last_success?: string
  last_error?: string
  store_bytes?: number
  /** Human-readable quota breaches; absent when nothing is over quota. */
  over_quota?: string[]
}

export interface DataPlanePlane {
  plane: string
  level: DataPlaneLevel
  reasons?: string[]
  details?: DataPlaneDetails
}

export interface DataPlaneStatus {
  status: DataPlaneLevel
  planes: DataPlanePlane[]
}

/**
 * Read the current projection status. Requires settings:read on the server.
 *
 * This endpoint answers with the bare payload, not the `{code, data}`
 * envelope the rest of the API uses: it is the authenticated twin of /ready,
 * which a probe reads directly. Using the envelope-aware helper here would
 * unwrap `data.data` and hand back undefined.
 */
export async function getDataPlaneStatus(): Promise<DataPlaneStatus> {
  const response = await getRaw<DataPlaneStatus>('/system/dataplane')
  return response.data
}
