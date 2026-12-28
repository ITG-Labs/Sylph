import { defineConfig } from 'vitepress'

const group = (text, pages) => ({
  text,
  items: Object.entries(pages).map(([slug, text]) => ({ text, link: `/guide/${slug}` }))
})

export default defineConfig({
  base: '/Sylph/',
  title: 'Sylph',
  lang: 'ru-RU',
  description: 'Панель управления Xray на ваших серверах',
  head: [['link', { rel: 'icon', href: '/Sylph/logo.svg' }]],
  appearance: 'dark',
  themeConfig: {
    logo: '/logo.svg',
    nav: [
      { text: 'Возможности', link: '/#features' },
      { text: 'Документация', link: '/guide/start', activeMatch: '/guide/' },
      { text: 'Релизы', link: '/releases' }
    ],
    socialLinks: [{ icon: 'github', link: 'https://github.com/ITG-Labs/Sylph' }],
    sidebar: {
      '/guide/': [
        group('Начало работы', { start: 'Быстрый старт', install: 'Установка', architecture: 'Архитектура' }),
        group('Панель', { nodes: 'Ноды', plans: 'Пользователи и тарифы', routing: 'Маршрутизация', bot: 'Telegram и ЮKassa' }),
        group('Наблюдение', { monitor: 'Мониторинг', collector: 'Подключение Collector' }),
        group('Обслуживание', { cli: 'Команды CLI', update: 'Обновление и откат', recovery: 'Резервные копии', troubleshooting: 'Решение проблем' })
      ]
    },
    outline: { label: 'На этой странице' },
    docFooter: { prev: 'Назад', next: 'Далее' },
    darkModeSwitchLabel: 'Тема',
    lightModeSwitchTitle: 'Светлая тема',
    darkModeSwitchTitle: 'Тёмная тема',
    sidebarMenuLabel: 'Разделы',
    returnToTopLabel: 'Наверх',
    skipToContentLabel: 'Перейти к содержанию',
    search: {
      provider: 'local',
      options: {
        translations: {
          button: { buttonText: 'Поиск', buttonAriaLabel: 'Поиск' },
          modal: {
            displayDetails: 'Показать подробности',
            resetButtonTitle: 'Очистить',
            backButtonTitle: 'Назад',
            noResultsText: 'Ничего не найдено',
            footer: { selectText: 'открыть', navigateText: 'выбрать', closeText: 'закрыть' }
          }
        }
      }
    }
  }
})
