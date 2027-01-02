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
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
// Card wrapper provided by AuthLayout
import { CheckCircle2, Eye, EyeOff, Loader2 } from 'lucide-react'
import { SubmitHandler, useForm } from 'react-hook-form'
import axios from 'axios'
import { useRouter } from 'next/navigation'

type Inputs = {
  username: string
  password: string
}

// Reset password 是从邮件链接打开的表单。和 verify-email 一样：用户可能
// 在邮件客户端 ↔ 浏览器之间切窗口，瞬时 toast 极容易被错过。所以这里把
// 关键结果（成功/失败）放在页面里持久显示：
//   - 成功 → 替换整个表单为可见的成功卡片 + 倒计时跳登录 + "立即去登录"按钮
//   - 失败 → 在表单上方挂一个常驻 banner，等用户下次提交才清掉（不依赖
//     toast 的自动消失定时器）
const SUCCESS_AUTO_REDIRECT_SECONDS = 5
const RESET_REQUEST_TIMEOUT_MS = 15000

type Status =
  | { kind: 'idle' }
  | { kind: 'submitting' }
  | { kind: 'success' }
  | { kind: 'error'; message: string }

function PasswordReset() {
  const router = useRouter()
  const { register, handleSubmit, formState: { errors } } = useForm<Inputs>()
  const [status, setStatus] = React.useState<Status>({ kind: 'idle' })
  const [countdown, setCountdown] = React.useState(SUCCESS_AUTO_REDIRECT_SECONDS)
  const submittingRef = React.useRef(false)

  // Auto-redirect with visible countdown after successful reset.
  React.useEffect(() => {
    if (status.kind !== 'success') return
    if (countdown <= 0) {
      router.replace('/login/')
      return
    }
    const id = setTimeout(() => setCountdown(c => c - 1), 1000)
    return () => clearTimeout(id)
  }, [status.kind, countdown, router])

  const onSubmit: SubmitHandler<Inputs> = data => {
    // 服务端 VerifyToken 一次消费即移除：用户在密码框按回车后再点提交，
    // 或者快速双击，都会让两次 POST 中第二次拿到 'invalid token'，并把
    // 已经成功的状态翻成 error。使用 ref 同步拦截，避免同 tick 重入。
    if (submittingRef.current || status.kind === 'submitting') return
    const hash = typeof window === 'undefined' ? '' : window.location.hash
    const params = hash ? new URLSearchParams(hash.substring(1)) : null
    const token = params?.get('passwordResetToken')?.trim()
    if (!token) {
      setStatus({ kind: 'error', message: '链接失效，请重新打开邮件中的链接' })
      return
    }
    submittingRef.current = true
    setStatus({ kind: 'submitting' })
    axios.post(
      '/authserver/resetPassword',
      {
        email: data.username,
        password: data.password,
        accessToken: token,
      },
      { timeout: RESET_REQUEST_TIMEOUT_MS },
    )
      .then(() => {
        setStatus({ kind: 'success' })
      })
      .catch(e => {
        submittingRef.current = false
        const response = e.response
        let message: string
        if (response && response.status >= 400 && response.status < 500) {
          message = response.data?.errorMessage ?? String(response.data ?? '重置失败')
        } else {
          message = '网络错误: ' + (e.message ?? '未知错误')
        }
        setStatus({ kind: 'error', message })
      })
  }

  const [showPassword, setShowPassword] = React.useState(false)
  const handleClickShowPassword = () => setShowPassword(show => !show)
  const handleMouseDownPassword = (event: React.MouseEvent<HTMLButtonElement>) => {
    event.preventDefault()
  }

  const toLogin = () => router.replace('/login/')

  if (status.kind === 'success') {
    return (
      <div className="flex flex-col items-center justify-center gap-4 py-8 px-4 text-center">
        <CheckCircle2 className="h-12 w-12 text-green-600" aria-hidden />
        <h2 className="text-xl font-semibold">密码重置成功</h2>
        <p className="text-sm text-muted-foreground">
          请使用新密码登录。
          {countdown > 0 ? ` ${countdown} 秒后自动跳转到登录页。` : ' 正在跳转…'}
        </p>
        <Button onClick={toLogin}>立即去登录</Button>
      </div>
    )
  }

  const submitting = status.kind === 'submitting'
  const errorMessage = status.kind === 'error' ? status.message : null

  return (
      <div>
        <h2 className="text-xl font-semibold mb-6">重置密码</h2>
        {errorMessage && (
          <div
            role="alert"
            aria-live="assertive"
            className="mb-4 rounded border border-destructive/50 bg-destructive/10 px-3 py-2 text-sm text-destructive break-all"
          >
            重置失败: {errorMessage}
          </div>
        )}
          <form autoComplete="off" onSubmit={handleSubmit(onSubmit)} className="space-y-4">
            <div className="space-y-1">
              <Label htmlFor="username-input">邮箱</Label>
              <Input
                id="username-input"
                type="email"
                required
                className={errors.username ? 'border-destructive' : ''}
                {...register('username', { required: true })}
              />
            </div>

            <div className="space-y-1">
              <Label htmlFor="password-input">新密码</Label>
              <div className="relative">
                <Input
                  id="password-input"
                  type={showPassword ? 'text' : 'password'}
                  required
                  minLength={6}
                  maxLength={72}
                  className={errors.password ? 'border-destructive pr-10' : 'pr-10'}
                  {...register('password', { required: true, minLength: 6, maxLength: 72 })}
                />
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="absolute right-0 top-0 h-full px-3 hover:bg-transparent"
                  onClick={handleClickShowPassword}
                  onMouseDown={handleMouseDownPassword}
                  aria-label="显示密码"
                >
                  {showPassword ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
                </Button>
              </div>
            </div>

            <div className="flex gap-2">
              <Button type="button" variant="outline" onClick={toLogin}>登录</Button>
              <Button type="submit" disabled={submitting}>
                {submitting && <Loader2 className="h-4 w-4 animate-spin" />}
                重置
              </Button>
            </div>
          </form>
      </div>
  )
}

export default PasswordReset
