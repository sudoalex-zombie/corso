import { useState } from 'react'
import { del, get, post, bytes, when, type Backup, type Repo } from '../api'
import { Badge, Confirm, Empty, ErrorBox, Page, can, navigate, useAction, useLoad, useMe } from '../ui'

export function Backups() {
  const { user } = useMe()
  const { data: repos } = useLoad(() => get<Repo[]>('/repos'))
  const [repo, setRepo] = useState(0)
  const [q, setQ] = useState('')
  const [remove, setRemove] = useState<Backup | null>(null)
  const { data, error } = useLoad(() => get<Backup[]>(`/backups?repo=${repo || ''}&resource=${encodeURIComponent(q)}`), [repo, q])
  const { busy, run } = useAction()

  return (
    <Page title="Backups">
      <p className="muted">
        Type a mailbox, user or site to find its backups, newest first. <strong>Download</strong> exports that backup to a zip you can
        save. Large exports can take a while; you can watch progress on the job page. Exports are kept on the server for 7 days.
      </p>
      <div className="row filters">
        <select value={repo} onChange={(e) => setRepo(Number(e.target.value))}>
          <option value={0}>All repositories</option>
          {repos?.map((r) => <option key={r.id} value={r.id}>{r.name}</option>)}
        </select>
        <input placeholder="Filter by mailbox, user or site" value={q} onChange={(e) => setQ(e.target.value)} />
      </div>
      <ErrorBox error={error} />
      {data && data.length === 0 && <Empty>No backups indexed. Run a policy, or use Refresh backup list on the repository.</Empty>}
      {data && data.length > 0 && (
        <table>
          <thead>
            <tr>
              <th>When</th>
              <th>Service</th>
              <th>Resource</th>
              <th>Repository</th>
              <th>Status</th>
              <th>Items</th>
              <th>Size</th>
              <th>Backup ID</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {data.map((b) => (
              <tr key={b.repoId + b.backupId}>
                <td className="nowrap">{when(b.startedAt)}</td>
                <td>{b.service}</td>
                <td>{b.resource}</td>
                <td>{repos?.find((r) => r.id === b.repoId)?.name || b.repoId}</td>
                <td><Badge state={b.errors ? 'partial' : b.status ? b.status.toLowerCase() : 'ok'} /></td>
                <td>{b.items}</td>
                <td>{bytes(b.bytes)}</td>
                <td><code className="small">{b.backupId}</code></td>
                <td className="nowrap">
                  {can(user, 'operator') && (
                    <button
                      className="small"
                      disabled={busy}
                      onClick={() =>
                        run(async () => {
                          const r = await post(`/repos/${b.repoId}/backups/${b.backupId}/export`)
                          navigate(`/jobs/${r.jobId}`)
                        }, 'Export started')
                      }
                    >
                      Download
                    </button>
                  )}
                  {can(user, 'admin') && (
                    <button className="ghost danger-text small" onClick={() => setRemove(b)}>Delete</button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {remove && (
        <Confirm
          title="Delete backup"
          word="DELETE"
          busy={busy}
          text={
            <>
              Delete the {remove.service} backup of <strong>{remove.resource}</strong> from {when(remove.startedAt)}? Data still
              referenced by other backups is kept; the rest is freed at the next maintenance. This can't be undone.
            </>
          }
          onClose={() => setRemove(null)}
          onConfirm={() =>
            run(async () => {
              const r = await del(`/repos/${remove.repoId}/backups/${remove.backupId}?confirm=${remove.backupId}`)
              setRemove(null)
              navigate(`/jobs/${r.jobId}`)
            }, 'Delete queued')
          }
        />
      )}
    </Page>
  )
}
