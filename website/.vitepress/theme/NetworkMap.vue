<script setup>
import { computed, ref } from 'vue'
import {
  Activity, Database, Link2, MonitorSmartphone, Network, PanelsTopLeft,
  RadioTower, Route, Send, Server, Unplug, X
} from '@lucide/vue'
import { withBase } from 'vitepress'

const services = {
  node: {
    name: 'Node', icon: Server, tone: 'sky', caption: 'Xray и агент',
    detail: 'Xray принимает трафик клиента. Агент получает настройки из Core и отправляет статистику по входам.'
  },
  bot: {
    name: 'Bot', icon: Send, tone: 'violet', caption: 'Telegram',
    detail: 'Бот показывает тарифы, выдаёт ссылку на подписку и передаёт уведомления ЮKassa в Core.'
  },
  panel: {
    name: 'Panel', icon: PanelsTopLeft, tone: 'teal', caption: 'Управление',
    detail: 'Панель меняет настройки через Core, а графики и журналы запрашивает напрямую у Monitor.'
  },
  client: {
    name: 'Клиент', icon: MonitorSmartphone, tone: 'sky', caption: 'Устройство',
    detail: 'Приложение загружает конфигурацию из Subs по HTTPS и подключается к выбранной ноде по VLESS.'
  },
  core: {
    name: 'Core', tone: 'violet', caption: 'Ядро Sylph',
    detail: 'Core проверяет права доступа и платежи, хранит данные в PostgreSQL и передаёт настройки агентам. Задачи по расписанию запускает cron.'
  },
  monitor: {
    name: 'Monitor', icon: Activity, tone: 'teal', caption: 'Наблюдение',
    detail: 'Monitor выполняет внешние проверки и отправляет оповещения в Telegram. Реестр хранится в SQLite, метрики и журналы — в VictoriaMetrics и VictoriaLogs.'
  },
  subs: {
    name: 'Subs', icon: Link2, tone: 'sky', caption: 'Подписки',
    detail: 'По ссылке подписки Subs получает из Core доступные входы и формирует конфигурацию для приложения или страницу с QR-кодом для браузера.'
  },
  db: {
    name: 'PostgreSQL', icon: Database, tone: 'violet', caption: 'База Core',
    detail: 'Здесь хранятся пользователи, тарифы, платежи и настройки нод. Только Core обращается к этой базе напрямую.'
  },
  collector: {
    name: 'Collector', icon: RadioTower, tone: 'teal', caption: 'Сбор данных',
    detail: 'Один Collector на машине собирает метрики всех контейнеров и журналы разрешённых приложений Sylph. При обрыве связи данные остаются в локальной очереди.'
  }
}

const links = {
  access: ['node', 'core', 'M16 16 H22 C38 16 28 50 44 50 H50'],
  config: ['subs', 'core', 'M16 84 H22 C38 84 28 50 44 50 H50'],
  admin: ['panel', 'core', 'M84 16 H78 C62 16 72 46 56 46 H50'],
  watch: ['monitor', 'core', 'M84 50 H50'],
  plans: ['bot', 'core', 'M50 16 V50'],
  storage: ['core', 'db', 'M50 50 V84'],
  vpn: ['client', 'node', 'M16 50 V16', 'VLESS'],
  download: ['client', 'subs', 'M16 50 V84', 'HTTPS'],
  charts: ['panel', 'monitor', 'M84 16 V50', 'HTTPS'],
  metrics: ['collector', 'monitor', 'M84 84 V50', 'mTLS']
}
const scenarios = [
  {
    name: 'Обзор', icon: Network, paths: Object.keys(links),
    detail: 'На схеме показан Sylph с расширенным мониторингом. Выберите сервис, чтобы увидеть его связи.'
  },
  {
    name: 'Трафик', icon: Route, paths: ['vpn'],
    detail: 'Клиент подключается напрямую к ноде. Xray направляет трафик по правилам маршрутизации. Данные соединения через Core не проходят.'
  },
  {
    name: 'Подписка', icon: Link2, paths: ['plans', 'storage', 'config', 'download'],
    detail: 'Бот выдаёт ссылку. Когда клиент открывает её, Subs запрашивает у Core доступные входы и возвращает готовую конфигурацию.'
  },
  {
    name: 'Мониторинг', icon: Activity, paths: ['metrics', 'charts', 'watch'],
    detail: 'Collector передаёт измерения в Monitor. Панель запрашивает их напрямую. Core и Monitor могут проверять доступность друг друга.'
  },
  {
    name: 'Отказ Core', icon: Unplug, paths: ['vpn', 'metrics', 'charts'],
    detail: 'Ноды продолжают работать с последней конфигурацией. В панели доступны метрики и журналы. Изменить доступ или обновить подписку до восстановления Core нельзя.'
  }
]

const scenario = ref(scenarios[0])
const selected = ref(null)
const activeLinks = computed(() => Object.entries(links).filter(([id, [a, b]]) =>
  selected.value ? [a, b].includes(selected.value) : scenario.value.paths.includes(id)
))
const activeServices = computed(() => new Set(activeLinks.value.flatMap(([, [a, b]]) => [a, b])))
const focus = computed(() => services[selected.value] ?? scenario.value)

function showScenario(item) {
  selected.value = null
  scenario.value = item
}

function select(id) {
  scenario.value = scenarios[0]
  selected.value = selected.value === id ? null : id
}
</script>

<template>
  <section class="network" aria-label="Схема Sylph" @keydown.esc="showScenario(scenarios[0])">
    <div class="modes" role="group" aria-label="Сценарии">
      <button v-for="item in scenarios" :key="item.name"
        :aria-pressed="!selected && scenario.name === item.name" @click="showScenario(item)">
        <component :is="item.icon" :size="16" />{{ item.name }}
      </button>
    </div>
    <div class="topology" :class="{ outage: scenario.name === 'Отказ Core' }">
      <svg class="paths" viewBox="0 0 100 100" preserveAspectRatio="none" fill="none" aria-hidden="true">
        <path v-for="([,, d], id) in links" :key="id" :d="d" class="track" />
        <g v-for="[id, [from, to, d]] in activeLinks" :key="id" :class="services[from].tone">
          <path :d="d" class="wire" />
          <path :d="d" class="pulse" pathLength="100" />
        </g>
      </svg>
      <div v-for="(service, id) in services" :key="id" class="slot">
        <button class="service" :class="[service.tone, id, { muted: !activeServices.has(id) }]"
          :aria-pressed="selected === id" :aria-label="service.name" @click="select(id)">
          <span class="symbol">
            <component v-if="service.icon" :is="service.icon" :stroke-width="1.8" />
            <Unplug v-else-if="scenario.name === 'Отказ Core'" />
            <img v-else :src="withBase('/logo.svg')" alt="" width="42" height="42">
          </span>
          <span class="label">{{ service.name }}
            <small>{{ id === 'core' && scenario.name === 'Отказ Core' ? 'Недоступен' : service.caption }}</small>
          </span>
        </button>
      </div>
      <template v-for="[id, [from, to, d, protocol]] in activeLinks" :key="id">
        <span v-if="protocol" class="protocol" :class="[id, services[from].tone]">{{ protocol }}</span>
      </template>
    </div>
    <div class="note" :class="focus.tone" aria-live="polite">
      <component :is="focus.icon || Network" :size="22" />
      <span>{{ focus.detail }}</span>
      <button v-if="selected" aria-label="Вернуться к обзору" @click="showScenario(scenarios[0])"><X :size="18" /></button>
    </div>
  </section>
</template>

<style scoped>
:global(.architecture .VPDoc .content-container) {
  max-width: 990px;
}
.network {
  --sky: #166ccc;
  --violet: #7247d4;
  --teal: #008477;
  --surface: #fff;
  --board: #f7f8ff;
  --accent: var(--violet);
  --danger: #c53c4f;
  container-type: inline-size;
  overflow: hidden;
  border: 1px solid var(--edge);
  background: var(--board);
  border-radius: 22px;
  margin: 27px 0;
  box-shadow: 0 15px 48px #1814330a;
}
:global(.dark .network) {
  --sky: #62bbff;
  --violet: #b89aff;
  --teal: #45ddc2;
  --surface: #151724;
  --board: #0e101c;
  --danger: #ff8994;
}
.sky { --accent: var(--sky) }
.violet { --accent: var(--violet) }
.teal { --accent: var(--teal) }
.network button {
  font-family: inherit;
  color: inherit;
  transition: background .2s, color .2s, opacity .2s, border-color .2s, box-shadow .2s;
}
.network button:focus-visible { outline: 2px solid var(--vp-c-brand-1); outline-offset: 3px }
.modes {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: center;
  border-bottom: 1px solid var(--edge);
  padding: 14px;
  gap: 6px;
}
.modes button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  padding: 9px clamp(9px, 2cqw, 23px);
  border-radius: 10px;
  color: var(--vp-c-text-2);
  font-weight: 540;
  font-size: 14px;
  line-height: 20px;
}
.modes button:hover, .note button:hover { color: var(--vp-c-text-1); background: var(--vp-c-default-soft) }
.modes button:last-child { --accent: var(--danger) }
.modes button[aria-pressed=true] {
  color: var(--accent);
  background: color-mix(in srgb,var(--accent) 12%,transparent);
  box-shadow: inset 0 0 0 1px color-mix(in srgb,var(--accent) 28%,transparent);
}
.topology {
  --accent: var(--violet);
  position: relative;
  display: grid;
  grid-template-columns: 32% 36% 32%;
  grid-template-rows: 32% 36% 32%;
  height: clamp(410px,50cqw,500px);
  isolation: isolate;
  background:
    radial-gradient(color-mix(in srgb, var(--vp-c-text-2) 14%,transparent) .8px, transparent .9px) center / 18px 18px,
    radial-gradient(ellipse 29% 56% at 50% 50%,color-mix(in srgb, var(--accent) 13%,transparent),transparent),
    radial-gradient(ellipse at 100% 20%,color-mix(in srgb,var(--teal) 7%,transparent),transparent 54%),
    radial-gradient(ellipse at 0 76%,color-mix(in srgb,var(--sky) 9%,transparent),transparent 54%);
}
.paths { position: absolute; inset: 0; width: 100%; height: 100%; z-index: -1 }
.paths path { vector-effect: non-scaling-stroke; stroke-width: 1.6 }
.track { stroke: var(--edge); stroke-dasharray: 4 5 }
.wire { stroke: var(--accent); opacity: .58 }
.paths .pulse {
  stroke: var(--accent);
  stroke-linecap: round;
  stroke-width: 3;
  stroke-dasharray: 5 95;
  filter: drop-shadow(0 0 4px var(--accent));
  animation: transfer 3.8s linear infinite;
}
.paths g:nth-of-type(even) .pulse { animation-delay: -1.7s }
.paths g:nth-of-type(3n) .pulse { animation-delay: -.8s }
@keyframes transfer { to { stroke-dashoffset: -100 } }
@media (prefers-reduced-motion: reduce) { .pulse { display: none } }
.protocol {
  position: absolute;
  left: 16%;
  top: 33%;
  transform: translate(-50%, -50%);
  font: 550 11px/1.6 var(--vp-font-family-mono);
  color: var(--accent);
  letter-spacing: .03em;
  background: var(--board);
  border: 1px solid var(--edge);
  border-radius: 7px;
  padding: 2px 9px;
  pointer-events: none;
}
.protocol.metrics, .protocol.charts { left: 84% }
.protocol.metrics, .protocol.download { top: 67% }
.slot { display: grid; place-items: center }
.service {
  position: relative;
  display: flex;
  align-items: center;
  width: clamp(154px, 21cqw, 204px);
  gap: clamp(9px, 1.4cqw, 16px);
  text-align: left;
  padding: clamp(10px, 1.65cqw, 17px);
  background: linear-gradient(110deg,color-mix(in srgb,var(--accent) 8%,transparent),transparent),var(--surface);
  border: 1px solid color-mix(in srgb,var(--accent) 34%,var(--surface));
  box-shadow: inset 0 1px 0 #ffffff0f,0 6px 18px #13133114;
  border-radius: 17px;
}
.symbol {
  width: clamp(34px, 4.3cqw, 42px);
  aspect-ratio: 1;
  display: grid;
  place-items: center;
  flex: none;
  border-radius: 12px;
  background: color-mix(in srgb,var(--accent) 12%,transparent);
  color: var(--accent);
}
.symbol svg { width: 57%; height: auto }
.label { font-size: clamp(15px, 1.8cqw, 18px); font-weight: 630; line-height: 1.3; letter-spacing: -.025em }
.label small { display: block; font-size: 13px; font-weight: 440; color: var(--vp-c-text-2); margin-top: 3px; letter-spacing: -.01em }
.network .core {
  width: clamp(166px,22cqw,218px);
  padding: clamp(16px,2.4cqw,24px);
  border-color: var(--accent);
  box-shadow: 0 0 0 6px color-mix(in srgb,var(--accent) 9%,transparent),0 0 48px color-mix(in srgb,var(--accent) 19%,transparent);
}
.core .label { font-size: clamp(21px,2.6cqw,25px) }
.network .core img { margin: 0; border-radius: 0 }
.outage, .outage .core { --accent: var(--danger) }
.outage .core small { color: var(--danger) }
.service.muted:not(.core) { opacity: .46; filter: grayscale(.8) }
.network .service:is(:hover,[aria-pressed=true],:focus-visible) {
  opacity: 1;
  filter: none;
  border-color: var(--accent);
  box-shadow: 0 0 0 4px color-mix(in srgb,var(--accent) 12%,transparent);
}
.note {
  display: flex;
  align-items: center;
  gap: 16px;
  padding: 18px 26px;
  border-top: 1px solid var(--edge);
  font-size: 15px;
  line-height: 1.55;
  min-height: 88px;
  color: var(--vp-c-text-2);
}
.note > svg { flex: none; color: var(--accent) }
.note button { margin-left: auto; padding: 7px; border-radius: 10px }
@container (max-width: 755px) {
  .modes { padding: 10px 6px; gap: 2px }
  .modes button { font-size: 13px; padding: 8px; gap: 5px }
  .label small { font-size: 12px }
}
@container (max-width: 615px) {
  .modes { display: grid; grid-template-columns: repeat(6,1fr); padding: 9px; gap: 4px }
  .modes button { grid-column: span 2; padding: 7px 1px; gap: 4px; font-size: clamp(11px,3.55cqw,14px) }
  .modes button:nth-last-child(-n+2) { grid-column: span 3 }
  .modes svg { width: 14px }
  .topology { height: 390px }
  .service, .network .core {
    flex-direction: column;
    justify-content: center;
    gap: 6px;
    width: 25cqw;
    height: 78px;
    padding: 4px 0;
    border-radius: 13px;
    text-align: center;
  }
  .network .core { width: 27cqw; height: 86px }
  .label { font-size: clamp(10px,3.55cqw,14px) }
  .core .label { font-size: 16px }
  .symbol { width: 32px; border-radius: 9px }
  .label small { display: none }
  .protocol { font-size: 10px; padding: 1px 5px }
  .note { align-items: flex-start; font-size: 14px; padding: 16px; gap: 10px }
  .note > svg { width: 17px }
  .note button { padding: 2px }
}
</style>
