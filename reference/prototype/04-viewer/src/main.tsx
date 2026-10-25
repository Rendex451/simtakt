import { createRoot } from 'react-dom/client'
import App from './App'
import './styles.css'

// Без StrictMode: в режиме разработки он монтирует компоненты дважды, и просмотрщик
// успевал открыть второе соединение со стримом сразу после закрытия первого.
// Isaac Sim держит одного клиента на сессию, и второе подключение получало
// «No offer is received from remote».
createRoot(document.getElementById('root')!).render(<App />)
