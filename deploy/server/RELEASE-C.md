# Согласованный выпуск профиля C

Для владельца действующей установки. Выполняйте блоки вручную, по порядку. При ошибке или расхождении остановитесь и перейдите к разделу 6. Не допускайте параллельных публикаций в main и других работ на хосте до конца проверки.

## 1. Хост до первого push

Согласуйте окно без лекций. Закройте новые старты на внешнем входе, включая `POST /tracking/api/lectures/<id>/start` и прямые пути в обход шлюза. Оставьте преподавателям возможность завершить текущие лекции. Дождитесь окончания. Если новые старты исключить нельзя, перенесите выпуск.

Далее на хосте используйте одну сессию Bash от root. Команды проекта идут от `itmo-deploy` с чистым окружением. Сохраните путь `$save`.

```bash
umask 077
set -o pipefail
root=/opt/itmo-monitoring
cd "$root/deploy"
save=$(mktemp -d "$root/backups/pre-C.XXXXXXXX")
echo "$save"
home=$(getent passwd itmo-deploy | cut -d: -f6)
as_itmo() { sudo -H -u itmo-deploy env -i HOME="$home" PATH=/usr/local/bin:/usr/bin:/bin "$@"; }
manage() { as_itmo python3 manage.py "$@"; }
archives() { as_itmo python3 lecture_logs.py --config lecture-logs.json "$@"; }
systemctl show itmo-update.timer -p ActiveState -p UnitFileState | tee "$save/timer"
systemctl show itmo-update.service itmo-lecture-logs.service -p Id -p ActiveState -p SubState -p Result
systemctl list-timers --all itmo-update.timer
archives status
manage status
```

`watch_updates.py` обновляет по одному образу. Разные CI заканчиваются в разное время. До любого push приостановите таймер. Запущенную службу обновления не прерывайте.

```bash
systemctl stop itmo-update.timer
systemctl show itmo-update.timer itmo-update.service -p Id -p ActiveState -p SubState -p Result -p Job
readlink -f current last-attempt previous
test ! -e failed-updates.json || cat failed-updates.json
```

Повторяйте проверку до `inactive` у таймера и сервиса, без ожидающей задачи или ошибки. При перезагрузке проверьте снова. Разберите любые незавершённые попытки, блокировки и отличия `last-attempt` от `current`. Для текущей успешной установки выполните проверку сейчас и повторите перед установкой файлов и перед deploy.

```bash
precheck() {
  local result
  archives status | python3 -c '
import json, sys
pending = [r["session_id"] for r in json.load(sys.stdin) if r["state"] not in ("completed","partial")]
print("Pending archives", pending)
sys.exit(bool(pending))' || return 1
  manage check || return 1
  result=$(manage compose exec -T db psql -X -At -U monitoring -d monitoring -v ON_ERROR_STOP=1 -c "
    SELECT version, dirty, (SELECT count(*) FROM universities_data.lecture_runs r
    WHERE NOT finished OR (to_jsonb(r)->>'drain_version'='1'
      AND NOT interrupted AND to_jsonb(r)->>'drain_cleanup_done'='false'))
    FROM public.schema_migrations;") || return 1
  echo "version|dirty|pending $result"
  [[ $result =~ ^(14|15|16)\|f\|0$ ]]
}
precheck
```

Ждите пустого списка и результата вида `14|f|0`, `15|f|0` или `16|f|0`. Проверьте последние архивы, их пропуски и все состояния `partial`. При проблемах остановитесь. Штатная блокировка по `ended_at` не охватывает весь период закрытия.

## 2. Локально после четырёх коммитов и push владельца

Перед push сверьте четыре основных каталога, новые миграции 00015/00016 в backend и переменные сборки frontend. Для одного домена оставьте `VITE_API_BASE`, `VITE_WS_EVENTS`, `VITE_FRAME_API_BASE`, `VITE_WS_BASE` пустыми или проверьте точные адреса публичного шлюза. Они встраиваются в JS. После push дождитесь четырёх успешных `CI and image`, шага публикации GHCR для linux/amd64 и `Server gateway config` в backend. Изменения только в `deploy/server/**` пропускают сборку образа backend. При необходимости запустите `deploy.yml` вручную для нужного main. Сверьте полный SHA каждого опубликованного коммита с HEAD соответствующего локального каталога и запишите четыре digest из итогов CI.

В корне проекта на Mac в Bash задайте `HOST` равным адресу учётной записи администратора для копирования. Используйте отдельный манифест. Вместо `:sha-` и 40 знаков допустим `@sha256:` и 64 знака из итогов соответствующего CI. Штатный `release.json` с `:main` для этого выпуска не подходит.

```bash
umask 077
kit=$(mktemp -d)
python3 - "$kit/release-C.json" <<'PY'
import json, pathlib, subprocess, sys
images = {}
for repo in ("backend", "face-recognizing", "face-tracking", "frontend"):
    sha = subprocess.check_output(["git", "-C", repo, "rev-parse", "HEAD"], text=True).strip()
    images[repo.replace("-", "_")] = f"ghcr.io/itmo-monitoring-system/{repo}:sha-{sha}"
pathlib.Path(sys.argv[1]).write_text(json.dumps(images, indent=2) + "\n")
PY
python3 backend/deploy/server/manage.py validate "$kit/release-C.json"
git -C backend archive --format=tar -o "$kit/server.tar" HEAD:deploy/server
(cd "$kit" && shasum -a 256 server.tar release-C.json | tee SHA256SUMS)
remote="itmo-C-$(git -C backend rev-parse HEAD)"
echo "$remote"
scp -r "$kit" "${HOST:?}:$remote"
```

`validate` проверяет только формат. Сверьте версии с опубликованными. Копируйте в новый каталог на хосте, не поверх старого комплекта.

## 3. Хостовые файлы и профиль

В сессии из шага 1 задайте `incoming` равным абсолютному пути к доставленному каталогу. Сверьте обе суммы с локальным выводом. Сохраните защищённую копию файлов и состояния ссылок отдельно от БД.

```bash
(cd "${incoming:?}" && sha256sum -c SHA256SUMS)
precheck
cp -a compose.yaml nginx.conf manage.py watch_updates.py lecture_logs.py lecture-logs.json "$save/"
cp -a ../configs/runtime.env /etc/systemd/system/itmo-lecture-logs.service "$save/"
readlink -f current last-attempt previous > "$save/releases"
journalctl --disk-usage
df -h "$root"
timedatectl show -p NTPSynchronized
systemd-analyze cat-config systemd/journald.conf
mkdir "$save/kit"
tar -xf "$incoming/server.tar" -C "$save/kit"
manifest="$PWD/$(basename "$save").json"
install -o itmo-deploy -g itmo-deploy -m 0600 "$incoming/release-C.json" "$manifest"
manage validate "$manifest" && precheck && bash "$save/kit/upgrade-lecture-logging.sh"
systemctl is-active itmo-lecture-logs.service
systemctl is-active systemd-journald.service
test -S "$root/lecture-log-control/control.sock"
grep -n requested_at lecture_logs.py
archives status
```

Образы не обновляют архиватор на хосте. Скрипт ставит `compose.yaml`, `nginx.conf`, `manage.py`, `watch_updates.py`, `lecture_logs.py` и `itmo-lecture-logs.service`, дополняет конфигурацию сокета, выдаёт доступ к журналу, включает и перезапускает архиватор. Таймер остаётся остановленным. Нужны синхронизированные часы, доступ к журналу и место для него, архива, образов, модели и дампа. При остановке трекинг передаёт `requested_at` в UTC, архиватор исключает более новые сессии той же лекции. Проверьте [настройки журнала](LECTURE_LOGGING.md), путь сокета и права в `lecture-logs.json`.

Проверьте только нужные ключи. Уже заданное значение 2 перекрывает новый дефолт. Если есть переопределения, исправьте в `/opt/itmo-monitoring/configs/runtime.env` только эти строки, без дублей. Для N установите `TILE_DETECT_EVERY_N_FRAMES=1`. Для трёх областей нужны `[]`, для трёх флагов `false`.

```bash
keys='TILE_DETECT_EVERY_N_FRAMES|FAR_DETECT_REGIONS|BROWSER_DETECT_REGION|BROWSER_DETECT_CENTER_REGION|BROWSER_DETECT_FOLLOW_CAMERA|BROWSER_CAMERA_SHIFT_ENABLED|BROWSER_FRESH_PROJECTION_ENABLED'
grep -E "^($keys)=" ../configs/runtime.env
grep -E "^[[:space:]]+($keys):" /opt/itmo-monitoring/deploy/compose.yaml
as_itmo docker compose -p itmo-monitoring --env-file ../configs/runtime.env --env-file current/images.env \
  -f compose.yaml --profile tools config --format json | python3 -c '
import json, re, sys
env = json.load(sys.stdin)["services"]["face_tracking"]["environment"]
print({k:v for k,v in env.items() if re.fullmatch(sys.argv[1], k)})' "$keys"
```

Отсутствие переопределений в `runtime.env` штатно. При необходимости используйте `sudoedit /opt/itmo-monitoring/configs/runtime.env` и повторите проверку. Не печатайте полный env, Compose или inspect.

## 4. Полный выпуск на хосте

Повторите шаг 1 при изменении состояния. Перед остановкой приложений штатный deploy проверит образы, получит SQL из образа backend и создаст `last-attempt`. Он проверяет отсутствие активных лекций под блокировкой. Код 75 означает отсрочку. Дождитесь окончания лекции, повторите проверки.

```bash
systemctl show itmo-update.timer itmo-update.service -p ActiveState -p Job
test "$(systemctl show itmo-update.timer -p ActiveState --value)" = inactive &&
test "$(systemctl show itmo-update.service -p ActiveState --value)" = inactive &&
precheck && manage deploy "${manifest:?}" 2>&1 | tee "$save/deploy.log"
```

Дождитесь `DEPLOY SUCCESS` и нулевого кода. Проверьте путь `Backup:`. После остановки приложений и готовности инфраструктуры выполняются `pg_dump -Fc`, проверка оглавления, `migrate up`, `model-preload`, затем backend → face_recognizing → face_tracking → frontend. Схема 14 проходит через 15 к 16. Не применяйте SQL поверх мигратора. Сохраните дамп до миграции отдельно. Чтение оглавления не заменяет проверку восстановления.

## 5. Приёмка и возврат таймера

```bash
manage status
manage check
cat current/status.txt current/schema.txt current/release.json
as_itmo python3 - <<'PY'
import manage as m
live = m.release_path('current')
assert live == m.release_path() and m.schema(live) == '16:false'
for name in m.SERVICES:
    cid = m.dc(live, 'ps', '-q', name, capture=True).stdout.strip()
    image = m.run(['docker','inspect','--format','{{.Config.Image}}',cid], capture=True).stdout.strip()
    print(name, image, flush=True)
    assert image == m.document(live / 'release.json')[name]
PY
manage compose exec -T face_tracking python -c '
from app.config import settings as s
for k in ("tile_detect_enabled","tile_detect_cols","tile_detect_rows","tile_detect_every_n_frames",
          "far_detect_regions","browser_detect_region","browser_detect_center_region",
          "browser_detect_follow_camera","browser_camera_shift_enabled","browser_fresh_projection_enabled"):
    print(k, getattr(s,k))'
manage compose exec -T face_tracking test -S /run/lecture-log-control/control.sock
manage compose exec -T face_recognizing printenv FACE_ANALYSIS_MODEL FACE_ANALYSIS_DET_SIZE
systemctl is-active itmo-lecture-logs.service
archives status
```

Сверьте четыре digest с итогами CI, `SUCCESS`, `16:false` и здоровье восьми служб Compose. Ожидаются включённые плитки 4×2, N=1, пустые области, три выключенных флага и `buffalo_m` 640. Снаружи проверьте HTTPS на своём домене и локальный шлюз. Подставьте в `PUBLIC` публичный origin без завершающего слеша, в `LID` ID разрешённой тестовой лекции.

```bash
for origin in http://127.0.0.1:18080 "${PUBLIC:?}"; do
  for route in /fizon/ /api/health /tracking/health /api/service "/api/service/lecture/${LID:?}/run-state"; do
    curl -sS --max-time 10 -o /dev/null -w '%{http_code} ' "$origin$route"
    echo "$route"
  done
done
```

В обоих случаях ждите 200, 200, 200, 404, 404. В Chrome под владельцем тестовой лекции откройте Network. Проверьте `GET /tracking/api/lectures/<id>/run-state` с ответом 200, правильным ID и состоянием. На время теста разрешите старт только проверяющему. Начните лекцию, подключитесь во второй вкладке с тем же UUID, проверьте оба WS, 1920×1080, 1× и 5 JPEG/с. Остановите, дождитесь `completed`, `cleanup_pending=false` и финального `GET /api/visits/teacher/lectures/<id>/runs/<uuid>/observations`. Сверьте обе выгрузки, проверьте устаревшее «Подключиться» без нового запуска. Дождитесь конца `post_roll_seconds` и состояния архива `completed` без пропусков. Задайте `archive` из поля `path` для этой сессии.

```bash
archives status
archives verify --path "${archive:?}"
precheck
as_itmo python3 - <<'PY'
import watch_updates as w
current = w.json.loads(w.CURRENT.read_text())
for name, repo in w.SERVICES.items():
    if w.digest(name, repo) != current[name]:
        raise SystemExit("Различается :main у " + name)
PY
cat "$save/timer"
```

Вызов `digest` скачивает образы для сравнения с тегами `:main` без смены контейнеров. При отличиях, незавершённых CI или ошибке оставьте таймер остановленным. До открытия доступа сверьте `failed-updates.json` и отсутствие новых публикаций. Лишь при исходном `ActiveState=active` выполните `systemctl start itmo-update.timer`. Исходно неактивный оставьте выключенным. Не меняйте `UnitFileState`. Проверьте `systemctl list-timers --all itmo-update.timer` и журнал первого цикла. После успешной приёмки верните обычный доступ.

## 6. При ошибке

1. Сохраните запрет новых стартов и паузу таймера. Активную лекцию не прерывайте. Зафиксируйте `manage status`, `readlink -f last-attempt current previous`, `status.txt` и `schema.txt` там, где они есть, состояние БД, манифесты и `failed-updates.json`. Последний файл может блокировать повтор конкретного digest. Не очищайте его вслепую. Защитите материалы от публикации.
2. Сохраните журналы в `$save` через `journalctl -u itmo-update.service -u itmo-lecture-logs.service --since today > "$save/units.log"` и `manage compose logs --tail 500 > "$save/apps.log" 2>&1`. Если БД доступна, выполните `manage backup` до любых работ по восстановлению и сохраните новый дамп отдельно. Сохраните очереди, активные ключи Redis, архивы и текущие данные.
3. Если повреждена только установка файлов и прежний комплект приложений и схема не менялись, в том же пустом окне восстановите файлы из копии. В иных случаях сначала согласуйте совместимые версии файлов, приложений и БД.

```bash
cp -a "$save"/{compose.yaml,nginx.conf,manage.py,watch_updates.py,lecture_logs.py,lecture-logs.json} .
cp -a "$save/runtime.env" ../configs/
cp -a "$save/itmo-lecture-logs.service" /etc/systemd/system/
systemctl daemon-reload
systemctl restart itmo-lecture-logs.service
archives status
manage check
```

4. После неудачного deploy смотрите `last-attempt`, последняя успешная версия может быть в `current`. После успешного выпуска предыдущая версия находится в `previous`. Только при совпадении чистой схемы с целевой и совместимых настройках после согласования доступен `manage rollback`. Он заменяет образы, БД не восстанавливает. При изменении схемы команда откажет. Приоритет у исправленного согласованного комплекта вперёд. Иначе восстановите предмиграционный дамп в отдельной БД, проверьте целостность и согласуйте перенос записей после копии, окно переключения и повторную приёмку. Не запускайте автоматически down-миграции и не форсируйте версию.
