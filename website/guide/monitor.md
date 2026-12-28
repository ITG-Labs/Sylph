# Мониторинг

Monitor отправляет оповещения в Telegram. В расширенном режиме доступны графики, внешние проверки, инциденты и журналы. Они работают и при отказе Core.

![Сетевой трафик, нагрузка серверов и инциденты](/panel-monitor.webp)

## Подготовка

- Выберите один сервер Monitor с локальным SSD и поддержкой жёстких ссылок.
- Откройте `9443/tcp` только для Panel, Core и Collector.
- Сохраните настройки, сертификаты и `sylph-monitor/data/monitor/state.json`.

## Расширенный режим

На компьютере с CA соберите два пакета сертификатов:

```sh
sylph certs bundle monitor --monitoring
sylph certs bundle core --monitoring
```

На сервере Monitor из прежнего рабочего каталога запустите установщик и передайте пакет Monitor:

```sh
sudo sylph install monitor --extended
```

Затем настройте остальные роли на их серверах:

1. **Panel** — выполните `sudo sylph install panel`. Укажите адрес Monitor: `https://<хост>:9443`.
2. **Core** — выполните `sudo sylph install core` с пакетом Core. Для взаимного контроля включите `SYLPH_WATCH_ENABLED` и задайте тот же адрес в `SYLPH_WATCH_URL`.
3. **Collector** — [подключите серверы](./collector.md) по одному.

::: details Оповещения при сбое Monitor
Чтобы Core мог отправлять сообщения, задайте `SYLPH_WATCH_BOT_TOKEN` и `SYLPH_WATCH_CHAT_IDS`. Токен даёт полные права бота. Для проверки без отправки оставьте оба поля пустыми.
:::

## Возврат к обычному режиму

1. Отключите взаимный контроль и удалите токен бота оповещений из настроек Core.
2. Очистите адрес Monitor в Panel и остановите Collector.
3. До смены версии выполните на сервере Monitor:

   ```sh
   sudo sylph monitor legacy
   ```

Для повторного включения используйте `sudo sylph install monitor --extended`. Не меняйте режим вручную в `.env`.
