import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// host: true — чтобы страницу можно было открыть с других машин в сети
export default defineConfig({
  plugins: [react()],
  server: { host: true, port: 5173 },
})
