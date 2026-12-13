import { get, post, type Policy, type Tenant } from '../api'
import { Badge, Card, ErrorBox, Link, Page, can, navigate, useAction, useLoad, useMe } from '../ui'

interface Review {
  paused: boolean
  restoredFrom: string
  tenants: Tenant[] | null
  policies: Policy[] | null
  repos: {
    id: number; name: string; kind: string; where: string; archive: boolean; status: string; detail: string
    activeHost: string | null; activeAt: string; warning: string
  }[]
}

// RestoreReview is shown after a config restore (and any time schedules are
// paused). Nothing runs until an admin clicks Enable.
export function RestoreReview() {
  const { user } = useMe()
  const { data, error, reload } = useLoad(() => get<Review>('/config/review'))
  const { busy, run } = useAction()
  const warnings = data?.repos.filter((r) => r.warning) || []

  return (
    <Page title="Review and enable">
      <ErrorBox error={error} />
      {data && (
        <>
          <Card>
            {data.paused ? (
              <p>
                <strong>Schedules are paused.</strong>{' '}
                {data.restoredFrom ? <>This server was restored from a config backup of {data.restoredFrom}. </> : null}
                Check that everything below looks right. When you click Enable, LibreArca connects to each repository and turns
                schedules on.
              </p>
            ) : (
              <p>Schedules are running. You can pause them here, for example before moving to a new server.</p>
            )}
          </Card>

          {warnings.map((r) => (
            <div key={r.id} className="error-box">
              <strong>{r.name}:</strong> {r.warning}
            </div>
          ))}

          <Card title="Tenants">
            <ul>
              {data.tenants?.map((t) => (
                <li key={t.id}>
                  {t.name}: secret {t.secretSet ? 'present' : 'missing'}
                  {t.daysToExpiry != null && <> · expires in {t.daysToExpiry} days</>}
                </li>
              ))}
            </ul>
            <Link to="/tenants">Edit tenants</Link>
          </Card>

          <Card title="Repositories">
            <table>
              <thead>
                <tr><th>Name</th><th>Where</th><th>Status</th><th>Last used by</th></tr>
              </thead>
              <tbody>
                {data.repos.map((r) => (
                  <tr key={r.id}>
                    <td>{r.name}</td>
                    <td><code className="small">{r.where}</code></td>
                    <td><Badge state={r.archive ? 'archive' : r.status} /> <span className="muted small">{r.detail}</span></td>
                    <td className="small">{r.activeHost ? `${r.activeHost} at ${new Date(r.activeAt).toLocaleString()}` : '—'}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            <Link to="/repos">Edit repositories</Link>
          </Card>

          <Card title="Policies">
            <ul>
              {data.policies?.map((p) => (
                <li key={p.id}>
                  {p.name}: {p.service}, <code>{p.schedule || 'manual'}</code> {p.enabled ? '' : '(disabled)'}
                </li>
              ))}
            </ul>
          </Card>

          {can(user, 'admin') && (
            <div className="row end">
              {data.paused ? (
                <button
                  className="primary big"
                  disabled={busy}
                  onClick={() =>
                    run(async () => {
                      await post('/config/enable', { paused: false })
                      navigate('/jobs')
                    }, 'Enabled. Connecting to repositories…')
                  }
                >
                  {warnings.length ? 'Enable anyway' : 'Enable'}
                </button>
              ) : (
                <button disabled={busy} onClick={() => run(() => post('/config/enable', { paused: true }), 'Schedules paused').then(reload)}>
                  Pause all schedules
                </button>
              )}
            </div>
          )}
        </>
      )}
    </Page>
  )
}
