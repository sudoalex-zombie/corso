import { useEffect, useState } from 'react'
import QRCode from 'qrcode'
import { post } from '../api'
import { ErrorBox, Field } from '../ui'

export function Setup({ onDone }: { onDone: () => void }) {
  const [token, setToken] = useState('')
  const [username, setUsername] = useState('admin')
  const [password, setPassword] = useState('')
  const [password2, setPassword2] = useState('')
  const [enroll, setEnroll] = useState<{ totpSecret: string; totpUrl: string } | null>(null)
  const [qr, setQr] = useState('')
  const [code, setCode] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (enroll) QRCode.toDataURL(enroll.totpUrl, { margin: 1, width: 200 }).then(setQr)
  }, [enroll])

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setError('')
    if (!enroll && password !== password2) return setError('The passwords do not match.')
    setBusy(true)
    try {
      const body: any = { token, username, password }
      if (enroll) {
        body.totpSecret = enroll.totpSecret
        body.totpCode = code
      }
      const r = await post('/setup/admin', body)
      if (r.enroll) setEnroll(r)
      else onDone()
    } catch (err: any) {
      setError(err.message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="auth">
      <form className="card auth-card" onSubmit={submit}>
        <h1>Welcome to LibreArca</h1>
        {!enroll ? (
          <>
            <p className="muted">
              Create the first admin. The setup token was printed by the installer. You can show it again with{' '}
              <code>sudo librearca setup-token</code>.
            </p>
            <Field label="Setup token">
              <input value={token} onChange={(e) => setToken(e.target.value)} autoFocus required />
            </Field>
            <Field label="Admin username">
              <input value={username} onChange={(e) => setUsername(e.target.value)} required />
            </Field>
            <Field label="Password" hint="At least 12 characters.">
              <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} minLength={12} required />
            </Field>
            <Field label="Password again">
              <input type="password" value={password2} onChange={(e) => setPassword2(e.target.value)} required />
            </Field>
          </>
        ) : (
          <>
            <p>
              Scan this with your authenticator app (Microsoft Authenticator, 1Password, Bitwarden, etc.), then enter the 6-digit
              code. Admins always use a second factor.
            </p>
            <div className="qr">{qr && <img src={qr} alt="Authenticator QR code" width={200} height={200} />}</div>
            <p className="muted small">
              Can't scan? Enter this key: <code>{enroll.totpSecret}</code>
            </p>
            <Field label="Code from the app">
              <input value={code} onChange={(e) => setCode(e.target.value)} inputMode="numeric" autoComplete="one-time-code" autoFocus required />
            </Field>
          </>
        )}
        <ErrorBox error={error} />
        <button className="primary" disabled={busy}>
          {enroll ? 'Create admin and sign in' : 'Continue'}
        </button>
      </form>
    </div>
  )
}

export function Login({ onDone }: { onDone: () => void }) {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const [needCode, setNeedCode] = useState(false)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setError('')
    setBusy(true)
    try {
      const r = await post('/auth/login', { username, password, code })
      if (r.needCode) setNeedCode(true)
      else onDone()
    } catch (err: any) {
      setError(err.message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="auth">
      <form className="card auth-card" onSubmit={submit}>
        <h1>Sign in to LibreArca</h1>
        <Field label="Username">
          <input value={username} onChange={(e) => setUsername(e.target.value)} autoFocus autoComplete="username" required />
        </Field>
        <Field label="Password">
          <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" required />
        </Field>
        {needCode && (
          <Field label="Authenticator code">
            <input value={code} onChange={(e) => setCode(e.target.value)} inputMode="numeric" autoComplete="one-time-code" autoFocus required />
          </Field>
        )}
        <ErrorBox error={error} />
        <button className="primary" disabled={busy}>
          Sign in
        </button>
      </form>
    </div>
  )
}
