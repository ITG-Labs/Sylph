<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/readme/banner-dark.svg">
  <img src=".github/assets/readme/banner-light.svg" alt="Sylph" width="100%">
</picture>

**VLESS-панель для Xray**

Управляйте нодами на своих серверах и продавайте подписки через Telegram.

[![CI](https://img.shields.io/github/actions/workflow/status/ITG-Labs/Sylph/ci.yml?branch=main&style=flat-square&label=CI&labelColor=25283d)](https://github.com/ITG-Labs/Sylph/actions/workflows/ci.yml)
[![Релиз](https://img.shields.io/github/v/release/ITG-Labs/Sylph?style=flat-square&label=релиз&labelColor=25283d&color=7555cc)](https://github.com/ITG-Labs/Sylph/releases/latest)
[![Лицензия](https://img.shields.io/github/license/ITG-Labs/Sylph?style=flat-square&label=лицензия&labelColor=25283d&color=2469b5)](LICENSE)

**[Установка](#установка)** · [Сайт](https://itg-labs.github.io/Sylph/) · [Документация](https://itg-labs.github.io/Sylph/guide/start.html) · [Архитектура](https://itg-labs.github.io/Sylph/guide/architecture.html) · [Галерея](#галерея) · [Релизы](https://github.com/ITG-Labs/Sylph/releases)

<a href="https://itg-labs.github.io/Sylph/"><img src=".github/assets/panel-overview.webp" alt="Сводка: пользователи, выручка, трафик и состояние нод. Перейти на сайт Sylph" width="100%"></a>

</div>

## Возможности

<table>
<tr>
<td width="50%" valign="top"><img src=".github/assets/readme/nodes.svg" width="26" align="absmiddle" alt=""> <b>Ноды</b><br>VLESS с REALITY и XHTTP, в том числе через CDN.</td>
<td width="50%" valign="top"><img src=".github/assets/readme/plans.svg" width="26" align="absmiddle" alt=""> <b>Тарифы</b><br>Пробный период, пулы трафика и лимиты устройств.</td>
</tr>
<tr>
<td valign="top"><img src=".github/assets/readme/bot.svg" width="26" align="absmiddle" alt=""> <b>Telegram</b><br>Оплата через ЮKassa и ссылка на подписку в боте.</td>
<td valign="top"><img src=".github/assets/readme/routing.svg" width="26" align="absmiddle" alt=""> <b>Маршруты</b><br>Каскады и правила по доменам, IP, GeoIP и GeoSite.</td>
</tr>
<tr>
<td valign="top"><img src=".github/assets/readme/monitor.svg" width="26" align="absmiddle" alt=""> <b>Мониторинг</b><br>Метрики, журналы и оповещения в Telegram.</td>
<td valign="top"><img src=".github/assets/readme/cli.svg" width="26" align="absmiddle" alt=""> <b>CLI</b><br>Сертификаты, установка и обновление ролей.</td>
</tr>
</table>

## Как устроен Sylph

Клиентский трафик идёт через ноды. Core управляет доступом, а Monitor следит за серверами даже при отказе Core.

<p align="center">
  <a href="https://itg-labs.github.io/Sylph/guide/architecture.html"><img src=".github/assets/readme/architecture.webp" width="72%" alt="Связи сервисов Sylph в расширенном режиме мониторинга"><br>Открыть интерактивную схему →</a>
</p>

## Системные требования

| Компонент | Минимум |
|---|---|
| Серверы | Linux amd64, Docker Engine, Docker Compose 2.24+ |
| Core | 2 vCPU, 2 ГБ RAM, 20 ГБ диска |
| Node, Panel, Bot, Subs, Monitor в режиме Telegram | По 1 vCPU и 1 ГБ RAM на роль |
| Monitor с метриками | Локальный SSD с поддержкой жёстких ссылок |
| Collector | Linux с cgroup v2, локальный Docker, место для очереди до 256 МиБ |
| Ваш компьютер | Linux или WSL для выпуска сертификатов |

Подготовьте три домена и двух Telegram-ботов. Приём платежей через ЮKassa можно подключить позже.

## Установка

Скачайте установщик на свой компьютер и каждый сервер:

```sh
curl -fLo sylph https://github.com/ITG-Labs/Sylph/releases/latest/download/sylph-linux-amd64
chmod +x sylph
sudo mv sylph /usr/local/bin/
```

Создайте сертификаты на своём компьютере. Закрытый ключ CA храните только у себя.

Порядок установки: **Core → Node → Panel → Subs → Bot → Monitor**.

[Пошаговая установка](https://itg-labs.github.io/Sylph/guide/install.html) · [Подключение мониторинга](https://itg-labs.github.io/Sylph/guide/monitor.html)

## Обновление

Сначала прочитайте [описание релиза](https://github.com/ITG-Labs/Sylph/releases/latest).
Порядок обновления ролей может отличаться от порядка установки. Создайте резервную копию.

На сервере с одной ролью выполните:

```sh
sudo sylph update
```

[Обновление и откат](https://itg-labs.github.io/Sylph/guide/update.html) · [Резервные копии](https://itg-labs.github.io/Sylph/guide/recovery.html)

## Галерея

<table>
<tr>
<td width="50%" align="center"><a href=".github/assets/panel-overview.webp"><img src=".github/assets/panel-overview.webp" alt="Выручка и состояние нод"></a><br><b>Сводка</b></td>
<td width="50%" align="center"><a href=".github/assets/panel-monitor.webp"><img src=".github/assets/panel-monitor.webp" alt="Нагрузка, доступность и инциденты"></a><br><b>Мониторинг</b></td>
</tr>
<tr>
<td align="center"><a href=".github/assets/panel-node.webp"><img src=".github/assets/panel-node.webp" alt="Настройки ноды и вход REALITY"></a><br><b>Нода</b></td>
<td align="center"><a href=".github/assets/panel-user.webp"><img src=".github/assets/panel-user.webp" alt="Подписка и устройства"></a><br><b>Пользователь</b></td>
</tr>
<tr>
<td align="center"><a href=".github/assets/panel-routing.webp"><img src=".github/assets/panel-routing.webp" alt="Профиль маршрутизации"></a><br><b>Маршруты</b></td>
<td align="center"><a href=".github/assets/panel-traffic.webp"><img src=".github/assets/panel-traffic.webp" alt="Расход трафика по дням"></a><br><b>Трафик</b></td>
</tr>
</table>

## Сообщество

- [Обсуждения](https://github.com/ITG-Labs/Sylph/discussions) — вопросы и идеи.
- [Issues](https://github.com/ITG-Labs/Sylph/issues) — сообщения об ошибках.
- [Разработка](CONTRIBUTING.md) — сборка, тесты и порядок внесения изменений.
- [Безопасность](SECURITY.md) — как сообщить об уязвимости приватно.
- [Правила общения](CODE_OF_CONDUCT.md).

## Лицензия

[AGPL-3.0](LICENSE) © 2026 ITG-Labs.

Если вы изменили Sylph и предоставляете доступ к изменённой версии по сети, предложите её пользователям исходный код на условиях AGPL-3.0.
