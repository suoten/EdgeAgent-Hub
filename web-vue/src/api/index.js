import axios from 'axios'
import { ElMessage } from 'element-plus'
import router from '@/router'

const api = axios.create({
  baseURL: '/api/v1',
  timeout: 30000,
  headers: { 'Content-Type': 'application/json' },
})

// 请求拦截器
api.interceptors.request.use((config) => {
  const token = localStorage.getItem('edgeagent_token')
  if (token) {
    config.headers.Authorization = `Bearer ${token}`
  }
  return config
})

// ── 静默 Refresh Token (PERF-06) ──
let refreshing = null // 并发 401 时共享同一个刷新请求
let lastErrorToast = 0 // 错误提示合并，避免弹窗轰炸

const clearAuth = () => {
  localStorage.removeItem('edgeagent_token')
  localStorage.removeItem('edgeagent_refresh_token')
  localStorage.removeItem('edgeagent_user')
  localStorage.removeItem('edgeagent_role')
}

const showToastOnce = (msg) => {
  const now = Date.now()
  if (now - lastErrorToast > 3000) {
    lastErrorToast = now
    ElMessage.error(msg)
  }
}

const doRefresh = async () => {
  const refreshToken = localStorage.getItem('edgeagent_refresh_token')
  if (!refreshToken) return null
  try {
    const resp = await axios.post('/api/v1/auth/refresh', { refresh_token: refreshToken })
    const { access_token } = resp.data || {}
    if (access_token) {
      localStorage.setItem('edgeagent_token', access_token)
      return access_token
    }
    return null
  } catch {
    // refresh 也失效：清理全部 Token
    return null
  }
}

// 响应拦截器
api.interceptors.response.use(
  (response) => response.data,
  async (error) => {
    const { config, response } = error
    if (!response) {
      if (error.code === 'ECONNABORTED') {
        showToastOnce('请求超时，请检查网络')
      } else {
        showToastOnce('网络异常，正在重试...')
      }
      return Promise.reject(error)
    }

    const { status, data } = response

    // 401 → 尝试静默续期（带并发锁，避免多个请求同时触发刷新风暴）
    if (status === 401 && !config._retried) {
      config._retried = true
      if (!refreshing) {
        refreshing = doRefresh().finally(() => { refreshing = null })
      }
      const newToken = await refreshing
      if (newToken) {
        config.headers.Authorization = `Bearer ${newToken}`
        return api.request(config)
      }
      // refresh 失败才踢回登录页（并清理全部 Token）
      clearAuth()
      showToastOnce('登录已过期，请重新登录')
      router.push('/login')
      return Promise.reject(error)
    }

    if (data && data.error) {
      showToastOnce(data.error)
    } else {
      showToastOnce(`请求失败 (${status})`)
    }
    return Promise.reject(error)
  }
)

export default api
