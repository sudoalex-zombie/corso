import { useEffect, useRef, useState } from 'react'
import { get, post, bytes, when, duration, type Job } from '../api'
import { Badge, Card, Empty, ErrorBox, Link, Page, can, query, useAction, useLoad, useMe } from '../ui'
import { JobTable } from './Dashboard'

export function Jobs() {
  const [state, setState] = useState('')
  const [kind, setKind] = useState('')
  const policy = query('policy')
  const { data, error } = useLoad(
    () => get<Job[]>(`/jobs?limit=200&state=${state}&kind=${kind}${policy ? '&policy=' + policy : ''}`),
    [state, kind, policy],
    5000,
  )

  return (
    <Page title="Jobs">
      <div className="row filters">
        <select value={state} onChange={(e) => setState(e.target.value)}>
          <option value="">Any state</option>
          {['queued', 'running', 'succeeded', 'skipped', 'failed', 'cancelled', 'interrupted'].map((s) => <option key={s}>{s}</option>)}
        </select>
        <select value={kind} onChange={(e) => setKind(e.target.value)}>
          <option value="">Any kind</option>
          {['backup', 'export', 'maintenance', 'discovery', 'repo-init', 'repo-connect', 'list-backups', 'delete-backup'].map((s) => <option key={s}>{s}</option>)}
        </select>
        {policy && <Link to="/jobs">Clear policy filter</Link>}
      </div>
      <ErrorBox error={error} />
      {data && (data.length ? <JobTable jobs={data} /> : <Empty>No jobs match.</Empty>)}
    </Page>
  )
}

export function JobDetail({ id }: { id: number }) {
  const { user } = useMe()
  const { data, error, reload } = useLoad(() => get<{ job: Job; hasLog: boolean }>(`/jobs/${id}`), [id], 4000)
  const [lines, setLines] = useState<string[]>([])
  const [streamState, setStreamState] = useState('connecting')
  const [follow, setFollow] = useState(true)
  const box = useRef<HTMLPreElement>(null)
  const { busy, run } = useAction()

  useEffect(() => {
    setLines([])
    const es = new EventSource(`/api/v1/jobs/${id}/stream`)
    let buf: string[] = []
    const flush = setInterval(() => {
      if (buf.length) {
        const add = buf
        buf = []
        setLines((l) => {
          const n = l.concat(add)
          return n.length > 20000 ? n.slice(n.length - 20000) : n
        })
      }
    }, 250)
    es.onmessage = (e) => buf.push(e.data)
    es.addEventListener('state', (e) => setStreamState((e as MessageEvent).data))
    es.addEventListener('end', () => {
      setStreamState('ended')
      es.close()
      reload()
    })
    es.onopen = () => setStreamState('live')
    es.onerror = () => setStreamState((s) => (s === 'ended' ? s : 'reconnecting'))
    return () => {
      clearInterval(flush)
      es.close()
    }
  }, [id, reload])

  useEffect(() => {
    if (follow && box.current) box.current.scrollTop = box.current.scrollHeight
  }, [lines, follow])

  const j = data?.job
  return (
    <Page
      title={j ? `Job ${j.id}: ${j.label || j.kind}` : `Job ${id}`}
      actions={
        j && (
          <>
            {can(user, 'operator') && (j.state === 'running' || j.state === 'queued') && (
              <button className="danger" disabled={busy} onClick={() => run(() => post(`/jobs/${id}/cancel`), 'Cancel requested').then(reload)}>
                Cancel
              </button>
            )}
            {can(user, 'operator') && (
              <button disabled={busy} onClick={() => run(() => post(`/jobs/${id}/pin`, { pinned: !j.pinned })).then(reload)}>
                {j.pinned ? 'Unpin log' : 'Pin log (keep past rotation)'}
              </button>
            )}
            {j.kind === 'export' && j.state === 'succeeded' && (
              <a className="button primary-link" href={`/api/v1/jobs/${id}/export`}>Download export</a>
            )}
            <a className="button" href={`/api/v1/jobs/${id}/log?download=1`}>Download log</a>
            <a className="button" href={`/api/v1/jobs/${id}/log?engine=1&download=1`}>Engine detail log</a>
          </>
        )
      }
    >
      <ErrorBox error={error} />
      {j && (
        <Card>
          <dl className="grid4">
            <dt>State</dt>
            <dd><Badge state={j.state} /></dd>
            <dt>Trigger</dt>
            <dd>{j.trigger}{j.debug ? ' (debug logging)' : ''}</dd>
            <dt>Queued</dt>
            <dd>{when(j.queuedAt)}</dd>
            <dt>Started</dt>
            <dd>{when(j.startedAt)}</dd>
            <dt>Finished</dt>
            <dd>{when(j.finishedAt)}</dd>
            <dt>Took</dt>
            <dd>{duration(j.startedAt, j.finishedAt)}</dd>
            <dt>Items</dt>
            <dd>{j.items}{j.skipped ? ` (${j.skipped} skipped)` : ''}</dd>
            <dt>Size</dt>
            <dd>{bytes(j.bytes)}</dd>
            <dt>Errors</dt>
            <dd className={j.errors ? 'warn' : ''}>{j.errors}</dd>
            <dt>Backup ID</dt>
            <dd><code className="small">{j.backupId || '—'}</code></dd>
            <dt>Exit code</dt>
            <dd>{j.exitCode ?? '—'}</dd>
          </dl>
          {j.summary && <p className={j.state === 'failed' ? 'bad' : 'muted'}>{j.summary}</p>}
        </Card>
      )}
      <Card
        title={
          <>
            Terminal output <span className="muted small">({streamState})</span>
          </>
        }
        actions={
          <label className="check small">
            <input type="checkbox" checked={follow} onChange={(e) => setFollow(e.target.checked)} /> Follow
          </label>
        }
      >
        <pre className="log" ref={box}>
          {lines.length ? lines.join('\n') : streamState === 'queued' ? 'Waiting for a free slot…' : ''}
        </pre>
      </Card>
      {j && (j.state === 'running' || j.state === 'queued') && <LiveDetail id={id} />}
    </Page>
  )
}

// LiveDetail shows what the engine is working on right now (folders and item
// counts), read from the engine's own detail log. Not saved anywhere new.
function LiveDetail({ id }: { id: number }) {
  const [lines, setLines] = useState<string[]>([])
  const [all, setAll] = useState(false)
  const [follow, setFollow] = useState(true)
  const box = useRef<HTMLPreElement>(null)

  useEffect(() => {
    setLines([])
    const es = new EventSource(`/api/v1/jobs/${id}/detail${all ? '?all=1' : ''}`)
    let buf: string[] = []
    const flush = setInterval(() => {
      if (buf.length) {
        const add = buf
        buf = []
        setLines((l) => {
          const n = l.concat(add)
          return n.length > 3000 ? n.slice(n.length - 3000) : n
        })
      }
    }, 300)
    es.onmessage = (e) => buf.push(e.data)
    es.addEventListener('end', () => es.close())
    return () => {
      clearInterval(flush)
      es.close()
    }
  }, [id, all])

  useEffect(() => {
    if (follow && box.current) box.current.scrollTop = box.current.scrollHeight
  }, [lines, follow])

  return (
    <Card
      title={
        <>
          Live detail <span className="muted small">(what the engine is doing now; not added to the job log)</span>
        </>
      }
      actions={
        <>
          <label className="check small">
            <input type="checkbox" checked={all} onChange={(e) => setAll(e.target.checked)} /> Every engine line
          </label>
          <label className="check small">
            <input type="checkbox" checked={follow} onChange={(e) => setFollow(e.target.checked)} /> Follow
          </label>
        </>
      }
    >
      <pre className="log short" ref={box}>
        {lines.length ? lines.join('\n') : 'Waiting for the engine… (folders show up here as they start; counts update every 1,000 items)'}
      </pre>
    </Card>
  )
}
