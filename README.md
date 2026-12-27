# WARP + Nekoray VPN (sing-box-lx / AmneziaWG)

GUI-приложение для Windows, объединяющее WARP (включая AmneziaWG) и подписки Nekoray в одном интерфейсе.  
Построено на Go + [walk](https://github.com/lxn/walk) с использованием форка [sing-box-lx](https://github.com/Leadaxe/sing-box-lx), который поддерживает AmneziaWG.

## Возможности

- **WARP / AmneziaWG** — загрузка `.conf` от portal.wg, поддержка полей `Jc`, `Jmin`, `Jmax`, `H1–H4`, `I1`.
- **Подписки Nekoray** — загрузка по URL, автоматическое декодирование Base64 и разбор URI (VLESS, VMess, Trojan, Shadowsocks, Hysteria2).
- **URL-пинг** — проверка задержки всех серверов из подписки через `https://www.gstatic.com/generate_204`, отображение результата в таблице.
- **Две колонки в таблице** — имя сервера, IP-адрес и пинг.
- **Тёмная тема Discord** — оформление в стиле Discord Dark, собственные цвета фона, полей, кнопок и таблицы.
- **Сохранение настроек** — путь к WARP-конфигу и URL подписки сохраняются в `settings.json` рядом с `.exe`.
- **Иконка приложения** — загружается из `icon.ico` рядом с `.exe` (если файл есть).
- **Корректное закрытие** — при закрытии окна VPN останавливается, TUN-адаптер освобождается, процесс завершается без «зависания» в диспетчере задач.
![alt text](image.png)
## Требования

- **Windows 10/11 x64** (запуск от имени администратора обязателен для создания TUN-интерфейса).
- **Go 1.26.0 или новее** (требуется для `sing-box-lx`).
- **Git** (для клонирования репозитория и подмодулей).
- **rsrc** (для встраивания манифеста и иконки в `.exe`).

## Сборка
### 1. Клонирование
```bash
git clone --recursive https://github.com/Vadit2020/warp-nekoray.git
cd warp-nekoray
```
Если без --recursive:

```bash
git submodule update --init --recursive
```
### 2. rsrc
```bash
go install github.com/akavel/rsrc@latest
```
Добавь %USERPROFILE%\go\bin в PATH.

### 3. Ресурсы
```bash
rsrc -manifest wngui.manifest -ico icon.ico -o rsrc.syso
```
rsrc.syso должен лежать рядом с wngui.go.

### 4. Сборка
```bash
set GOOS=windows
set GOARCH=amd64
go build -tags "with_utls,with_gvisor,with_quic,with_awg,with_wireguard" -ldflags="-H windowsgui -s -w" -o warp-vpn.exe .
```
Теги: with_utls, with_gvisor, with_quic, with_awg, with_wireguard.

### GitHub Codespaces
Code → Codespaces → Create codespace on main.

В терминале:

```bash
go install github.com/akavel/rsrc@latest
export PATH="$PATH:$(go env GOPATH)/bin"
git submodule update --init --recursive
GOOS=windows GOARCH=amd64 go build \
  -tags "with_utls,with_gvisor,with_quic,with_awg,with_wireguard" \
  -ldflags="-H windowsgui -s -w" \
  -o warp-vpn.exe .
  ```
Скачай warp-vpn.exe.

## Использование
Запусти warp-vpn.exe от администратора.

WARP: Browse WARP .conf... → выбрать .conf → Start WARP.

Подписка: вставить URL → Load → Ping All → выбрать сервер → Start VPN (subscription).

Stop — остановить режим.

Настройки
settings.json рядом с .exe:
```
json
{
  "warp_path": "C:\\Users\\user\\warpgen.conf",
  "sub_url": "https://example.com/subscription"
}
```
### AmneziaWG
portal.wg генерирует AmneziaWG (Jc, Jmin, Jmax, H1–H4, I1). Стандартный sing-box их не поддерживает — используется Leadaxe/sing-box-lx. Поля передаются в корень wireguard endpoint. Без тега with_awg конфиг не загрузится.

### Troubleshooting
```Проблема	                            Решение
The object already exists	            Конфликт TUN. Используются warp-tun и 172.31.255.1/30. Удалить старые Wintun-адаптеры.
TTM_ADDTOOL failed	                    Нет манифеста Common Controls v6. Пересобрать rsrc.syso с -manifest.
Кнопки белые	                        Нет манифеста или не сработал owner-draw. Пересобрать rsrc.syso.
Шапка таблицы белая	                    Нет манифеста Common Controls v6.
unknown field	                        Нужна sing-box v1.14.7-lx.49+.
undefined: utls.HelloChrome_155	        Не подключён utls-lx в go.mod.
undefined: device.DecoyPacketsFunc	    Не подключён wireguard-go-awg2-lx в go.mod.
Процесс висит после закрытия	        Нужен актуальный wngui.go с Closing() и os.Exit(0).
Лог: wngui-error.log рядом с .exe.
```
## Обновление
```bash
git submodule update --remote
go get -u
go mod tidy
```
## Лицензия
sing-box-lx — GPL-3.0

walk — BSD-3-Clause

wireguard-go-awg2-lx — MIT

utls-lx — BSD-3-Claus
