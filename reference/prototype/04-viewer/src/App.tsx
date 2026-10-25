import { useCallback, useMemo, useState } from 'react'
import SessionViewer, { type StreamTarget, type ViewerStatus } from './SessionViewer'

// Параметры берутся из адресной строки, чтобы ссылкой на сессию можно было поделиться:
// http://<хост>:5173/?server=10.142.0.15&port=49100
function readTarget(): StreamTarget {
  const q = new URLSearchParams(location.search)
  const server = q.get('server') ?? ''
  return {
    signalingServer: server,
    signalingPort: Number(q.get('port') ?? 49100),
    mediaServer: q.get('media') ?? server,
  }
}

const STATUS_TEXT: Record<ViewerStatus, string> = {
  idle: 'Не подключено',
  connecting: 'Подключение…',
  streaming: 'Стрим идёт',
  stopped: 'Стрим остановлен',
  error: 'Ошибка подключения',
}

export default function App() {
  const initial = useMemo(readTarget, [])
  const [form, setForm] = useState(initial)
  const [active, setActive] = useState<StreamTarget | null>(initial.signalingServer ? initial : null)
  const [status, setStatus] = useState<ViewerStatus>('idle')
  const [detail, setDetail] = useState<string>()

  const onStatus = useCallback((s: ViewerStatus, d?: string) => {
    setStatus(s)
    setDetail(d)
  }, [])

  const connect = () => {
    const q = new URLSearchParams({
      server: form.signalingServer,
      port: String(form.signalingPort),
      media: form.mediaServer || form.signalingServer,
    })
    history.replaceState(null, '', `?${q}`)
    setActive({ ...form, mediaServer: form.mediaServer || form.signalingServer })
  }

  return (
    <div className="shell">
      <header className="bar">
        <label>
          Адрес сессии
          <input
            value={form.signalingServer}
            onChange={(e) => setForm({ ...form, signalingServer: e.target.value })}
            placeholder="10.142.0.15"
          />
        </label>
        <label className="narrow">
          Порт сигнализации
          <input
            type="number"
            value={form.signalingPort}
            onChange={(e) => setForm({ ...form, signalingPort: Number(e.target.value) })}
          />
        </label>
        <label>
          Адрес медиа
          <input
            value={form.mediaServer}
            onChange={(e) => setForm({ ...form, mediaServer: e.target.value })}
            placeholder="как у сессии"
          />
        </label>
        {active ? (
          <button onClick={() => { setActive(null); setStatus('idle') }}>Отключиться</button>
        ) : (
          <button onClick={connect} disabled={!form.signalingServer}>Подключиться</button>
        )}
        <p className={`status status-${status}`} role="status">
          {STATUS_TEXT[status]}
          {detail ? `: ${detail}` : ''}
        </p>
      </header>
      {active ? (
        <SessionViewer key={JSON.stringify(active)} target={active} onStatus={onStatus} />
      ) : (
        <div className="empty">
          Укажите адрес сессии — это IP её пода в <code>kubectl -n aura-proto get pods -o wide</code>. Нужен включённый NetBird.
        </div>
      )}
    </div>
  )
}
