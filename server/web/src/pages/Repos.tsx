import { useState } from 'react'
import { del, get, post, put, bytes, ago, type Repo, type Tenant } from '../api'
import { Badge, Card, Confirm, Empty, ErrorBox, Field, Modal, Page, can, navigate, useAction, useLoad, useMe } from '../ui'

export function Repos() {
  const { user } = useMe()
  const { data, error, reload } = useLoad(() => get<Repo[]>('/repos'), [], 10000)
  const { data: tenants } = useLoad(() => get<Tenant[]>('/tenants'))
  const [edit, setEdit] = useState<Repo | 'new' | null>(null)
  const [remove, setRemove] = useState<Repo | null>(null)
  const [pass, setPass] = useState<Repo | null>(null)
  const { busy, run } = useAction()

  const job = (r: Repo, what: string, label: string) =>
    run(async () => {
      const res = await post(`/repos/${r.id}/${what}`)
      if (res.jobId) navigate(`/jobs/${res.jobId}`)
    }, label)

  return (
    <Page title="Repositories" actions={can(user, 'admin') && <button className="primary" onClick={() => setEdit('new')}>Add repository</button>}>
      <p className="muted">
        A repository is where backups are stored: an S3 bucket (Garage, MinIO, TrueNAS, AWS, Backblaze) or a local folder. Its password
        encrypts everything in it. Keep a copy of that password outside this server: without it the backups can't be read.
      </p>
      <ErrorBox error={error} />
      {data && data.length === 0 && <Empty>No repositories yet.</Empty>}
      {data?.map((r) => (
        <Card
          key={r.id}
          title={
            <>
              {r.name} <Badge state={r.archive ? 'archive' : r.status} />
            </>
          }
          actions={
            <>
              {can(user, 'admin') && r.status === 'new' && !r.archive && <button disabled={busy} onClick={() => job(r, 'init', 'Initialize queued')}>Initialize new repo</button>}
              {can(user, 'operator') && <button disabled={busy} onClick={() => job(r, 'connect', 'Connect queued')}>Connect</button>}
              {can(user, 'operator') && !r.archive && <button disabled={busy} onClick={() => job(r, 'maintenance', 'Maintenance queued')}>Run maintenance</button>}
              {can(user, 'operator') && <button disabled={busy} onClick={() => job(r, 'refresh', 'Refresh queued')}>Refresh backup list</button>}
              {can(user, 'admin') && <button onClick={() => setEdit(r)}>Edit</button>}
              {can(user, 'admin') && <button onClick={() => setPass(r)}>Change password</button>}
              {can(user, 'admin') && <button className="ghost danger-text" onClick={() => setRemove(r)}>Remove</button>}
            </>
          }
        >
          {r.statusDetail && <p className={r.status === 'error' ? 'bad' : 'muted'}>{r.statusDetail}</p>}
          <dl className="grid2">
            <dt>Storage</dt>
            <dd>
              {r.kind === 's3' ? (
                <code>
                  {r.disableTls ? 'http' : 'https'}://{r.endpoint || 's3.amazonaws.com'}/{r.bucket}/{r.prefix}
                </code>
              ) : (
                <code>{r.path}</code>
              )}
              {r.skipVerify && <span className="warn"> · certificate not verified</span>}
            </dd>
            {r.kind === 's3' && (
              <>
                <dt>Access key</dt>
                <dd><code>{r.accessKeyHint || 'not set'}</code></dd>
              </>
            )}
            <dt>Tenant</dt>
            <dd>{tenants?.find((t) => t.id === r.tenantId)?.name || r.tenantId}</dd>
            <dt>Repo ID</dt>
            <dd><code>{r.corsoRepoId || '—'}</code></dd>
            <dt>Backups</dt>
            <dd>
              {r.backupCount} indexed, {bytes(r.backupBytes)} read from M365
            </dd>
            <dt>Last maintenance</dt>
            <dd>{ago(r.lastMaintained)}</dd>
            <dt>Maintenance owner</dt>
            <dd className="muted small">
              {r.maintUser}@{r.maintHost}
            </dd>
          </dl>
        </Card>
      ))}
      {edit && tenants && (
        <RepoForm repo={edit === 'new' ? null : edit} tenants={tenants} onClose={() => setEdit(null)} onSaved={() => (setEdit(null), reload())} />
      )}
      {pass && <PassphraseForm repo={pass} onClose={() => setPass(null)} />}
      {remove && (
        <Confirm
          title="Remove repository"
          word={remove.name}
          busy={busy}
          text={<>LibreArca forgets this repository. The data in the bucket or folder is <strong>not</strong> deleted.</>}
          onClose={() => setRemove(null)}
          onConfirm={() => run(() => del(`/repos/${remove.id}`), 'Repository removed').then((ok) => ok && (setRemove(null), reload()))}
        />
      )}
    </Page>
  )
}

function RepoForm({ repo, tenants, onClose, onSaved }: { repo: Repo | null; tenants: Tenant[]; onClose: () => void; onSaved: () => void }) {
  const [f, setF] = useState({
    tenantId: repo?.tenantId || tenants[0]?.id || 0,
    name: repo?.name || '',
    kind: repo?.kind || 's3',
    endpoint: repo?.endpoint || '',
    bucket: repo?.bucket || '',
    prefix: repo?.prefix || '',
    region: repo?.region || '',
    disableTls: repo?.disableTls || false,
    skipVerify: repo?.skipVerify || false,
    path: repo?.path || '',
    accessKey: '',
    secretKey: '',
    passphrase: '',
    archive: repo?.archive || false,
    maintUser: repo?.maintUser || '',
    maintHost: repo?.maintHost || '',
  })
  const [pass2, setPass2] = useState('')
  const [test, setTest] = useState<{ ok: boolean; message: string } | null>(null)
  const { busy, run } = useAction()
  const set = (k: string, v: any) => setF({ ...f, [k]: v })

  const save = () => {
    if (!repo && f.passphrase !== pass2) return run(async () => { throw new Error('The repository passwords do not match.') })
    return run(() => (repo ? put(`/repos/${repo.id}`, f) : post('/repos', f)), 'Repository saved').then((ok) => ok && onSaved())
  }

  return (
    <Modal title={repo ? `Edit ${repo.name}` : 'Add repository'} onClose={onClose}>
      <div className="stack">
        {tenants.length === 0 && <div className="error-box">Add a tenant first.</div>}
        <div className="row">
          <Field label="Name">
            <input value={f.name} onChange={(e) => set('name', e.target.value)} />
          </Field>
          <Field label="Tenant">
            <select value={f.tenantId} onChange={(e) => set('tenantId', Number(e.target.value))}>
              {tenants.map((t) => <option key={t.id} value={t.id}>{t.name}</option>)}
            </select>
          </Field>
          <Field label="Type">
            <select value={f.kind} onChange={(e) => set('kind', e.target.value)} disabled={!!repo}>
              <option value="s3">S3 bucket</option>
              <option value="filesystem">Local folder</option>
            </select>
          </Field>
        </div>
        {f.kind === 's3' ? (
          <>
            <div className="row">
              <Field label="Endpoint" hint="host:port, for example truenas.lan:3900. Empty means AWS.">
                <input value={f.endpoint} onChange={(e) => set('endpoint', e.target.value)} />
              </Field>
              <Field label="Region" hint="Garage usually needs garage.">
                <input value={f.region} onChange={(e) => set('region', e.target.value)} />
              </Field>
            </div>
            <div className="row">
              <Field label="Bucket">
                <input value={f.bucket} onChange={(e) => set('bucket', e.target.value)} />
              </Field>
              <Field label="Prefix" hint="Optional folder inside the bucket.">
                <input value={f.prefix} onChange={(e) => set('prefix', e.target.value)} />
              </Field>
            </div>
            <div className="row">
              <Field label={repo ? 'Access key (empty keeps current)' : 'Access key'}>
                <input value={f.accessKey} onChange={(e) => set('accessKey', e.target.value)} autoComplete="off" />
              </Field>
              <Field label={repo ? 'Secret key (empty keeps current)' : 'Secret key'}>
                <input type="password" value={f.secretKey} onChange={(e) => set('secretKey', e.target.value)} autoComplete="off" />
              </Field>
            </div>
            <label className="check">
              <input type="checkbox" checked={f.disableTls} onChange={(e) => set('disableTls', e.target.checked)} /> Use plain HTTP (only on a trusted LAN)
            </label>
            <label className="check">
              <input type="checkbox" checked={f.skipVerify} onChange={(e) => set('skipVerify', e.target.checked)} /> Accept a self-signed certificate
            </label>
          </>
        ) : (
          <Field label="Folder" hint="An absolute path the librearca user can write, for example a mounted NFS share.">
            <input value={f.path} onChange={(e) => set('path', e.target.value)} />
          </Field>
        )}
        {!repo && (
          <div className="row">
            <Field label="Repository password" hint="Encrypts the backups. Store it in your password manager.">
              <input type="password" value={f.passphrase} onChange={(e) => set('passphrase', e.target.value)} autoComplete="new-password" />
            </Field>
            <Field label="Repository password again">
              <input type="password" value={pass2} onChange={(e) => setPass2(e.target.value)} autoComplete="new-password" />
            </Field>
          </div>
        )}
        <label className="check">
          <input type="checkbox" checked={f.archive} onChange={(e) => set('archive', e.target.checked)} /> Archive (read-only: no new backups, kept for restores)
        </label>
        {test && <div className={test.ok ? 'ok-box' : 'error-box'}>{test.message}</div>}
        <div className="row end">
          {f.kind === 's3' && (
            <button disabled={busy} onClick={() => run(async () => setTest(await post('/repos/test', { ...f, id: repo?.id || 0 })))}>
              Test bucket
            </button>
          )}
          <button className="primary" disabled={busy} onClick={save}>Save</button>
        </div>
      </div>
    </Modal>
  )
}

function PassphraseForm({ repo, onClose }: { repo: Repo; onClose: () => void }) {
  const [cur, setCur] = useState('')
  const [n1, setN1] = useState('')
  const [n2, setN2] = useState('')
  const { busy, run } = useAction()
  return (
    <Modal title={`Change password for ${repo.name}`} onClose={onClose}>
      <div className="stack">
        <p className="muted">
          This re-encrypts the repository key. Old config bundles still hold the old password: download a fresh bundle afterwards.
        </p>
        <Field label="Current password"><input type="password" value={cur} onChange={(e) => setCur(e.target.value)} /></Field>
        <Field label="New password"><input type="password" value={n1} onChange={(e) => setN1(e.target.value)} /></Field>
        <Field label="New password again"><input type="password" value={n2} onChange={(e) => setN2(e.target.value)} /></Field>
        <div className="row end">
          <button
            className="primary"
            disabled={busy || !n1 || n1 !== n2}
            onClick={() => run(() => post(`/repos/${repo.id}/passphrase`, { current: cur, new: n1 }), 'Password changed').then((ok) => ok && onClose())}
          >
            Change password
          </button>
        </div>
      </div>
    </Modal>
  )
}
