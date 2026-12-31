import { create as createAxios } from 'axios'
import type { AxiosInstance, AxiosRequestConfig, AxiosResponse, InternalAxiosRequestConfig } from 'axios'
import { setAuthStorage, getCsrfToken, clearAuthStorage } from '@/store/modules/auth/shared'
import { router } from '@/router'
import { GODDI_REQUEST_CONFIG, SKIP_REFRESH_HEADER } from '@/service/request/goddi'
import { normalizeList } from '@/service/request/goddi-helpers'
import { $t } from '@/locales'

export interface ApiResponse<T = unknown> {
  code: number
  message: string
  data: T
}

/**
 * Error thrown for a failed request.
 *
 * `payload` carries the response envelope's `data`. The backend uses it to
 * return something the UI has to render rather than something it can restate
 * as a sentence -- a rejected import answers 400 with the per-line reasons,
 * and without this field the reason never reaches the operator, who is left
 * with "import failed" and a file to re-read by eye.
 *
 * A class rather than an interface so callers can narrow with `instanceof`;
 * anything else rejects with the raw axios error.
 */
export class ApiError extends Error {
  code?: number
  status?: number
  payload?: unknown
  problemCode?: string
  requestId?: string

  constructor(
    message: string,
    options: {
      code?: number
      status?: number
      payload?: unknown
      problemCode?: string
      requestId?: string
    } = {}
  ) {
    super(message)
    this.name = 'ApiError'
    this.code = options.code
    this.status = options.status
    this.payload = options.payload
    this.problemCode = options.problemCode
    this.requestId = options.requestId
  }
}

interface ProblemBody {
  code?: string
  requestId?: string
  title?: string
  detail?: string
}

// RFC9457 responses carry stable machine codes and request ids. Their prose
// is not localised, so the UI must never show it as a translated message; it
// falls back to one generic translated sentence and keeps the machine values
// for support. Vue text interpolation escapes them, so a hostile parameter
// cannot become markup.
function problemError(data: unknown, status: number): ApiError | null {
  if (!data || typeof data !== 'object' || !('code' in data) || typeof (data as ProblemBody).code !== 'string') {
    return null
  }
  const problem = data as ProblemBody
  const message = $t('common.problemGeneric')
  const codeLine = problem.code
    ? $t('common.problemCodeTemplate', { code: problem.code })
    : ''
  const requestLine = problem.requestId
    ? $t('common.problemRequestIdTemplate', { requestId: problem.requestId })
    : ''
  return new ApiError([message, codeLine, requestLine].filter(Boolean).join(' '), {
    status,
    payload: data,
    problemCode: problem.code,
    requestId: problem.requestId
  })
}

function apiError(message: string, data: unknown, status?: number, code?: number): ApiError {
  return new ApiError(message, { code, status, payload: data })
}

export interface PaginatedApiResponse<T = unknown> {
  code: number
  message: string
  data: T[]
  meta: {
    total: number
    page: number
    page_size: number
    pages: number
  }
}

// Dev mode with vite proxy: route through the template's proxy pattern so the
// browser talks to the vite dev server (avoids CORS), which forwards to the
// GoDDI backend (VITE_SERVICE_BASE_URL in .env.test). In all other cases the
// backend serves the UI and API on the same origin, so '/api/v1' is correct.
const client: AxiosInstance = createAxios({ ...GODDI_REQUEST_CONFIG })

interface PendingRequest {
  resolve: (value?: unknown) => void
  reject: (reason?: unknown) => void
}

let isRefreshing = false
let pendingQueue: PendingRequest[] = []

function subscribeTokenRefresh(cb: PendingRequest) {
  pendingQueue.push(cb)
}

function onTokenRefreshed() {
  pendingQueue.forEach((cb) => cb.resolve())
  pendingQueue = []
}

function onTokenRefreshFailed(err: unknown) {
  pendingQueue.forEach((cb) => cb.reject(err))
  pendingQueue = []
}

function getStoredToken(): string {
  return sessionStorage.getItem('token') || ''
}

async function doRefresh(): Promise<void> {
  const currentToken = getStoredToken()
  if (!currentToken) {
    throw new Error('No token available for refresh')
  }
  // The refresh endpoint authenticates via Bearer token (not body).
  const response = await client.post<ApiResponse<{ token: string; csrf_token: string; expires_in: number }>>(
    '/auth/refresh',
    {},
    { headers: { [SKIP_REFRESH_HEADER]: '1' } }
  )
  const result = response.data.data
  setAuthStorage(result.token, result.csrf_token)
}

// Request interceptor: add Authorization header and CSRF token
client.interceptors.request.use(
  (config: InternalAxiosRequestConfig) => {
    const token = getStoredToken()
    if (token && config.headers) {
      config.headers.Authorization = `Bearer ${token}`
    }
    const csrfToken = getCsrfToken()
    if (csrfToken && config.headers) {
      config.headers['X-CSRF-Token'] = csrfToken
    }
    return config
  },
  (error) => Promise.reject(error)
)

// Response interceptor: handle errors, refresh on 401, then extract data
client.interceptors.response.use(
  (response: AxiosResponse) => {
    const data = response.data as ApiResponse
    if (data.code !== undefined && data.code !== 0) {
      return Promise.reject(apiError(data.message || 'Request failed', data.data, response.status, data.code))
    }
    return response
  },
  async (error) => {
    const originalRequest = error.config as InternalAxiosRequestConfig & { isRetryAttempt?: boolean; _skipRefresh?: boolean }
    const isRefreshRequest = originalRequest?.headers?.[SKIP_REFRESH_HEADER] !== undefined

    if (error.response) {
      const status = error.response.status
      const isAuthEndpoint = ['/auth/login', '/auth/refresh', '/auth/oidc'].some(url => originalRequest?.url?.includes(url))
      if (status === 401 && !originalRequest.isRetryAttempt && !isRefreshRequest && !isAuthEndpoint) {
        originalRequest.isRetryAttempt = true

        if (isRefreshing) {
          // Wait for the in-progress refresh to complete, then retry
          return new Promise((resolve, reject) => {
            subscribeTokenRefresh({ resolve, reject })
          }).then(() => {
            const token = getStoredToken()
            if (token && originalRequest.headers) {
              originalRequest.headers.Authorization = `Bearer ${token}`
            }
            return client.request(originalRequest)
          })
        }

        isRefreshing = true
        try {
          await doRefresh()
          isRefreshing = false
          onTokenRefreshed()
          const token = getStoredToken()
          if (token && originalRequest.headers) {
            originalRequest.headers.Authorization = `Bearer ${token}`
          }
          return client.request(originalRequest)
        } catch (refreshErr) {
          isRefreshing = false
          onTokenRefreshFailed(refreshErr)
          // Refresh failed: invalidate local auth state immediately so the UI
          // is consistent with the server. We do NOT call authStore.logout()
          // here because that would issue another /auth/logout request against
          // an already-expired session, racing with the refresh failure and
          // potentially masking the real cause. Clearing tokens is enough.
          clearAuthStorage()
          router.push('/login')
          return Promise.reject(refreshErr)
        }
      }

      const data = error.response.data as ApiResponse
      const problem = problemError(data, status)
      if (problem) {
        return Promise.reject(problem)
      }
      const message = data?.message || error.message || $t('common.problemGeneric')
      return Promise.reject(apiError(message, data?.data, status, data?.code))
    }
    return Promise.reject(error)
  }
)

// Helper functions for common API patterns
export function getRaw<T = unknown>(url: string, config?: AxiosRequestConfig): Promise<AxiosResponse<T>> {
  return client.get<T>(url, config)
}

export function postRaw<T = unknown>(url: string, data?: unknown, config?: AxiosRequestConfig): Promise<AxiosResponse<T>> {
  return client.post<T>(url, data, config)
}

export function deleteRaw<T = unknown>(url: string, config?: AxiosRequestConfig): Promise<AxiosResponse<T>> {
  return client.delete<T>(url, config)
}

export async function get<T>(url: string, params?: Record<string, unknown>): Promise<T> {
  const response = await client.get<ApiResponse<T>>(url, { params })
  return response.data.data
}

export async function getList<T>(
  url: string,
  params?: Record<string, unknown>,
  signal?: AbortSignal
): Promise<{ data: T[]; collection?: string; meta: PaginatedApiResponse<T>['meta'] }> {
  const response = await client.get<unknown>(url, { params, signal })
  const list = normalizeList<T>(response.data)
  const collection = response.headers['x-goddi-log-collection']
  return collection === undefined ? list : { ...list, collection: String(collection) }
}

export async function post<T>(url: string, data?: unknown): Promise<T> {
  const response = await client.post<ApiResponse<T>>(url, data)
  return response.data.data
}

export async function put<T>(url: string, data?: unknown): Promise<T> {
  const response = await client.put<ApiResponse<T>>(url, data)
  return response.data.data
}

export async function del<T = void>(url: string): Promise<T> {
  const response = await client.delete<ApiResponse<T>>(url)
  return response.data.data
}