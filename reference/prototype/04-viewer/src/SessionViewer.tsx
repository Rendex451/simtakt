import { useEffect, useRef, useState } from 'react'
// API сверено с документацией библиотеки 5.x и web-viewer-sample (ветка «local»).
// В старых версиях библиотеки вместо streamSource/StreamType используется
// `source: 'local'` и AppStreamer.setup(). Если сборка ругается на типы —
// сверить с src/AppStream.tsx в github.com/NVIDIA-Omniverse/web-viewer-sample.
import { AppStreamer, StreamType } from '@nvidia/omniverse-webrtc-streaming-library'

export type StreamTarget = {
  signalingServer: string // IP пода сессии или имя хоста шлюза
  signalingPort: number // 49100 напрямую; 443 через шлюз на следующем шаге
  mediaServer: string // всегда IP пода: медиа идёт по UDP напрямую через маршрут NetBird
}

export type ViewerStatus = 'idle' | 'connecting' | 'streaming' | 'stopped' | 'error'

type Props = {
  target: StreamTarget
  onStatus: (status: ViewerStatus, detail?: string) => void
}

const VIDEO_ID = 'remote-video'
const AUDIO_ID = 'remote-audio'

export default function SessionViewer({ target, onStatus }: Props) {
  const started = useRef(false)
  const [, force] = useState(0)

  useEffect(() => {
    // StrictMode в dev вызывает эффект дважды; библиотека держит одно соединение на страницу
    if (started.current) return
    started.current = true
    onStatus('connecting')

    AppStreamer.connect({
      streamSource: StreamType.DIRECT,
      streamConfig: {
        signalingServer: target.signalingServer,
        signalingPort: target.signalingPort,
        mediaServer: target.mediaServer,
        videoElementId: VIDEO_ID,
        audioElementId: AUDIO_ID,
        authenticate: false, // токен и шлюз — на шаге 2 проверки
        maxReconnects: 10,
        nativeTouchEvents: true,
        width: 1920,
        height: 1080,
        fps: 60,
        onStart: (message: { action?: string; status?: string; info?: string }) => {
          if (message.action === 'start' && message.status === 'success') onStatus('streaming')
          else if (message.status === 'error') onStatus('error', message.info)
          force((n) => n + 1)
        },
        onUpdate: () => {},
        onCustomEvent: (message: unknown) => console.debug('[kit]', message),
        onStop: () => onStatus('stopped'),
        onTerminate: () => onStatus('stopped'),
      },
    }).catch((err: unknown) => onStatus('error', String(err)))

    // Закрытие вкладки тоже должно завершать сессию: иначе Isaac Sim может
    // продолжать считать её занятой и не принимать следующее подключение.
    const onPageHide = () => { AppStreamer.terminate().catch(() => {}) }
    window.addEventListener('pagehide', onPageHide)

    return () => {
      window.removeEventListener('pagehide', onPageHide)
      AppStreamer.terminate().catch(() => {})
      started.current = false
    }
  }, [target, onStatus])

  return (
    <div className="stage">
      {/* tabIndex нужен, чтобы клавиатура и мышь уходили в Isaac Sim */}
      <video id={VIDEO_ID} className="video" tabIndex={-1} playsInline muted autoPlay />
      <audio id={AUDIO_ID} muted />
    </div>
  )
}
