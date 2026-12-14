import { get, bytes, ago, duration, type Health, type Job } from '../api'
import { Badge, Card, Empty, ErrorBox, Link, Page, useLoad } from '../ui'

interface Dash {
  health: Health
  running: Job[] | null
  queued: Job[] | null
  queuedCount: number
  runningCount: number
  recent: Job[] | null
  backupCount: number
  backupBytes: number
  uptime: number
  version: string
  blackout: boolean
}

const statusText = { green: 'All good', yellow: 'Needs attention', red: 'Action needed' }

export function Dashboard() {
  const { data, error } = useLoad(() => get<Dash>('/dashboard'), [], 5000)

  return (
    <Page title="Dashboard">
      <ErrorBox error={error} />
      {data && (
        <>
          <div className={'health-banner ' + data.health.status}>
            <div className="dot" />
            <div>
              <strong>{statusText[data.health.status]}</strong>
              {data.blackout && <span className="muted"> · inside the blackout window, scheduled backups wait</span>}
            </div>
          </div>

          {data.health.items && data.health.items.length > 0 && (
            <Card title="Things to look at">
              <ul className="health-list">
                {data.health.items.map((h, i) => (
                  <li key={i}>
                    <Badge state={h.level} />
                    <div>
                      <div>{h.link ? <Link to={h.link}>{h.what}</Link> : h.what}</div>
                      <div className="muted small">{h.detail}</div>
                    </div>
                  </li>
                ))}
              </ul>
            </Card>
          )}

          <div className="stats">
            <div className="stat">
              <div className="num">{data.runningCount}</div>
              <div className="muted">running</div>
            </div>
            <div className="stat">
              <div className="num">{data.queuedCount}</div>
              <div className="muted">queued</div>
            </div>
            <div className="stat">
              <div className="num">{data.backupCount}</div>
              <div className="muted">backups indexed</div>
            </div>
            <div className="stat">
              <div className="num">{bytes(data.backupBytes)}</div>
              <div className="muted">read from M365</div>
            </div>
          </div>

          {(data.running || []).length > 0 && (
            <Card title="Running now">
              <JobTable jobs={data.running || []} />
            </Card>
          )}

          <Card title="Recent jobs" actions={<Link to="/jobs">All jobs</Link>}>
            {(data.recent || []).length ? <JobTable jobs={data.recent || []} /> : <Empty>No jobs yet. Add a tenant, a repository and a policy to start.</Empty>}
          </Card>
        </>
      )}
    </Page>
  )
}

export function JobTable({ jobs }: { jobs: Job[] }) {
  return (
    <table>
      <thead>
        <tr>
          <th>#</th>
          <th>Job</th>
          <th>State</th>
          <th>Started</th>
          <th>Took</th>
          <th>Items</th>
          <th>Size</th>
          <th>Errors</th>
        </tr>
      </thead>
      <tbody>
        {jobs.map((j) => (
          <tr key={j.id}>
            <td>
              <Link to={`/jobs/${j.id}`}>{j.id}</Link>
            </td>
            <td>
              <Link to={`/jobs/${j.id}`}>{j.label || j.kind}</Link>
              <div className="muted small">
                {j.kind} · {j.trigger}
                {j.debug ? ' · debug' : ''}
                {j.pinned ? ' · pinned' : ''}
              </div>
            </td>
            <td>
              <Badge state={j.state} />
            </td>
            <td title={j.startedAt}>{j.startedAt ? ago(j.startedAt) : j.state === 'queued' ? 'waiting' : ''}</td>
            <td>{duration(j.startedAt, j.finishedAt)}</td>
            <td>{j.items || ''}</td>
            <td>{j.bytes ? bytes(j.bytes) : ''}</td>
            <td className={j.errors ? 'warn' : ''}>{j.errors || ''}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}
