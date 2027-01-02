/*
 * Copyright (C) 2023-2025. Gardel <gardel741@outlook.com> and contributors
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

'use client'

import React from 'react'
import { useRouter } from 'next/navigation'
import { CheckCircle2, Loader2, XCircle } from 'lucide-react'
import { isTokenFresh, loadAuthState } from '@/lib/auth'
import { Button } from '@/components/ui/button'
import axios from 'axios'

// 邮件验证结果在页面内常驻显示，而不是 toast。toast 默认 4 秒就消失，
// 用户从邮件客户端切回浏览器极容易错过提示——这是先前用户报告的痛点。
// 这里把状态留在页面上：错误必须用户手动确认，成功也带可见倒计时。
type VerifyState =
  | { kind: 'noToken' }
  | { kind: 'verifying' }
  | { kind: 'success' }
  | { kind: 'error'; message: string }

const SUCCESS_AUTO_REDIRECT_SECONDS = 5
const VERIFY_REQUEST_TIMEOUT_MS = 15000

export default function Home() {
  const router = useRouter()
  const [state, setState] = React.useState<VerifyState>({ kind: 'verifying' })
  const dest = React.useMemo(
    () => (isTokenFresh(loadAuthState()) ? '/user/' : '/login/'),
    [],
  )
  const [countdown, setCountdown] = React.useState(SUCCESS_AUTO_REDIRECT_SECONDS)
  // 服务端 VerifyToken 一次消费即从缓存移除，因此 React 18 严格模式 / Next 路由
  // 预取造成的 useEffect 双触发会让第二次 POST 返回 'invalid token'，并把已经
  // 验证成功的页面翻成错误态。这里用 ref 守门，确保整页生命周期内只发一次。
  const verifyDispatched = React.useRef(false)

  React.useEffect(() => {
    if (typeof window === 'undefined') return
    const params = new URLSearchParams(window.location.hash.substring(1))

    if (!params.has('emailVerifyToken')) {
      setState({ kind: 'noToken' })
      router.replace(dest)
      return
    }

    if (verifyDispatched.current) return
    verifyDispatched.current = true

    const token = params.get('emailVerifyToken')?.trim()
    if (!token) {
      setState({ kind: 'error', message: '链接缺少验证令牌，请重新打开邮件中的链接' })
      return
    }
    axios
      .post(
        '/authserver/verifyEmail',
        { accessToken: token },
        { timeout: VERIFY_REQUEST_TIMEOUT_MS },
      )
      .then(() => setState({ kind: 'success' }))
      .catch(e => {
        const response = e.response
        let message: string
        if (response && response.status >= 400 && response.status < 500) {
          message =
            response.data?.errorMessage ?? String(response.data ?? response.statusText ?? '验证失败')
        } else {
          // 超时 / 服务挂起也会走到这一分支：旧实现没设 timeout，spinner 会
          // 永远转下去；现在统一退化为 error 态让用户看到可操作按钮。
          message = '网络错误: ' + (e.message ?? '未知错误')
        }
        setState({ kind: 'error', message })
      })
  }, [router, dest])

  // Visible countdown then auto-redirect on success.
  React.useEffect(() => {
    if (state.kind !== 'success') return
    if (countdown <= 0) {
      router.replace(dest)
      return
    }
    const id = setTimeout(() => setCountdown(c => c - 1), 1000)
    return () => clearTimeout(id)
  }, [state.kind, countdown, router, dest])

  if (state.kind === 'verifying' || state.kind === 'noToken') {
    return (
      <div className="flex justify-center items-center min-h-[50vh]">
        <Loader2 className="animate-spin h-8 w-8" />
      </div>
    )
  }

  if (state.kind === 'success') {
    return (
      <div className="flex flex-col items-center justify-center min-h-[50vh] gap-4 px-4 text-center">
        <CheckCircle2 className="h-12 w-12 text-green-600" aria-hidden />
        <h2 className="text-xl font-semibold">邮箱验证通过</h2>
        <p className="text-sm text-muted-foreground">
          {countdown > 0 ? `${countdown} 秒后自动跳转` : '正在跳转…'}
        </p>
        <Button onClick={() => router.replace(dest)}>立即继续</Button>
      </div>
    )
  }

  // state.kind === 'error'
  return (
    <div className="flex flex-col items-center justify-center min-h-[50vh] gap-4 px-4 text-center">
      <XCircle className="h-12 w-12 text-destructive" aria-hidden />
      <h2 className="text-xl font-semibold">邮箱验证失败</h2>
      <p
        className="text-sm text-muted-foreground break-all max-w-md"
        role="alert"
        aria-live="assertive"
      >
        {state.message}
      </p>
      <p className="text-xs text-muted-foreground">
        链接可能已过期或已被使用。请重新发送验证邮件或注册新账户。
      </p>
      <div className="flex gap-2 flex-wrap justify-center">
        <Button variant="outline" onClick={() => router.replace('/login/')}>
          返回登录
        </Button>
        <Button variant="outline" onClick={() => router.replace('/reset/?type=register')}>
          重新发送验证邮件
        </Button>
        <Button onClick={() => router.replace('/register/')}>重新注册</Button>
      </div>
    </div>
  )
}
