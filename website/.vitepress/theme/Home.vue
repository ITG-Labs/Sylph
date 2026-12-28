<script setup>
import { ref } from 'vue'
import { withBase } from 'vitepress'
import {
  Activity, ArrowRight, ArrowUpRight, ChartNoAxesCombined, ChevronRight,
  Expand, LayoutDashboard, Send, Server, Terminal, Users, Waypoints, X
} from '@lucide/vue'
import latest from '../../.generated/latest.json'
import Waves from './Waves.vue'

const screens = [
  ['Сводка', 'overview', LayoutDashboard],
  ['Мониторинг', 'monitor', Activity],
  ['Ноды', 'node', Server],
  ['Пользователи', 'user', Users],
  ['Маршрутизация', 'routing', Waypoints],
  ['Трафик', 'traffic', ChartNoAxesCombined]
]
const features = [
  [Server, 'Ноды Xray', 'Добавляйте входы VLESS с REALITY или XHTTP. Подключайте CDN и следите за трафиком каждой ноды.', 'nodes'],
  [Users, 'Подписки и тарифы', 'Объединяйте входы в группы, задавайте лимиты трафика и устройств для каждого тарифа.', 'plans'],
  [Send, 'Telegram и ЮKassa', 'Клиенты выбирают тариф, оплачивают подписку и получают ссылку на подключение прямо в боте.', 'bot'],
  [Waypoints, 'Маршрутизация', 'Выбирайте путь трафика по доменам, IP и геокатегориям. Настраивайте правила на нодах и в клиентах.', 'routing'],
  [Activity, 'Мониторинг', 'Проверяйте доступность сервисов, нагрузку и журналы. Получайте оповещения о сбоях в Telegram.', 'monitor'],
  [Terminal, 'Управление через CLI', 'Устанавливайте роли, обновляйте сервисы и выпускайте сертификаты одной утилитой.', 'cli']
]
const active = ref(0)
const zoom = ref(null)
const screenshot = () => withBase(`/panel-${screens[active.value][1]}.webp`)
const guide = slug => withBase(`/guide/${slug}.html`)
</script>

<template>
  <div class="landing">
    <Waves />
    <section class="intro">
      <a class="version" :href="withBase('/releases.html')">
        <i></i> Sylph {{ latest }} <ChevronRight :size="14" />
      </a>
      <h1>VLESS-панель для <span>Xray</span></h1>
      <p>Управляйте нодами, подписками и платежами на своих серверах. <br>Подключайте клиентов через Telegram и следите за трафиком.</p>
      <div class="actions">
        <a class="primary" :href="guide('install')">Начать установку <ArrowRight :size="18" /></a>
        <a class="secondary" href="https://github.com/ITG-Labs/Sylph">
          <svg width="19" height="19" viewBox="0 0 16 16" aria-hidden="true" fill="currentColor">
            <path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38l-.01-1.49c-2.23.49-2.7-1.08-2.7-1.08-.36-.93-.89-1.18-.89-1.18-.73-.5.06-.49.06-.49.8.06 1.22.83 1.22.83.71 1.22 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.88.31-1.59.82-2.15-.08-.2-.35-1.02.08-2.12 0 0 .67-.21 2.2.82A7.7 7.7 0 0 1 8 3.72c.68 0 1.36.09 2 .27 1.53-1.03 2.2-.82 2.2-.82.43 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.55.74.55 1.49l-.01 2.33c0 .21.15.46.55.38A8 8 0 0 0 8 0Z"/>
          </svg>
          GitHub
        </a>
      </div>
    </section>
    <section class="showcase" aria-label="Интерфейс панели">
      <div class="screens" role="group" aria-label="Раздел панели">
        <button v-for="([name, key, icon], index) in screens" :key="key"
          :aria-label="name" :aria-pressed="active === index" @click="active = index">
          <component :is="icon" :size="16" /><span>{{ name }}</span>
        </button>
        <button class="expand" aria-label="Увеличить снимок" @click="zoom.showModal()"><Expand :size="17" /></button>
      </div>
      <button class="shot" aria-label="Открыть на весь экран" @click="zoom.showModal()">
        <img :src="screenshot()" :alt="screens[active][0]" width="1440" height="900" fetchpriority="high">
      </button>
      <dialog ref="zoom" :aria-label="screens[active][0]" @click.self="zoom.close()">
        <button aria-label="Закрыть" @click="zoom.close()"><X /></button>
        <img :src="screenshot()" :alt="screens[active][0]">
      </dialog>
    </section>
    <section id="features">
      <h2>Возможности Sylph</h2>
      <div class="grid">
        <a v-for="[icon, name, text, slug] in features" :key="slug" :href="guide(slug)">
          <component :is="icon" class="feature-icon" :size="24" />
          <ArrowUpRight class="arrow" :size="18" />
          <h3>{{ name }}</h3>
          <p>{{ text }}</p>
        </a>
      </div>
    </section>
    <footer>
      <a :href="withBase('/')"><img :src="withBase('/logo.svg')" width="23" alt="">Sylph</a>
      <a :href="guide('start')">Документация</a>
      <a href="https://github.com/ITG-Labs/Sylph/discussions">Обсуждения</a>
      <a href="https://github.com/ITG-Labs/Sylph/blob/main/LICENSE">AGPL-3.0</a>
    </footer>
  </div>
</template>
