# Gophprofile

Сервис аватаров: HTTP API → PostgreSQL / S3 (MinIO) → Kafka → worker, который создаёт миниатюры.

## Запуск

```sh
cp .env.example .env
docker compose up -d --build
```

Сервисы мониторинга запускаются вместе с приложением. Для локального окружения используются пароли из `.env.example`.

- Приложение: http://localhost:3200/web/upload
- Grafana: http://localhost:3000 — `admin` / `admin` (переопределяются в `.env`). Папка **Gophprofile** содержит Service overview, HTTP RED, Resources и Business KPIs.
- Jaeger: http://localhost:16686 — сервисы `gophprofile-server` и `gophprofile-worker`.
- Prometheus: http://localhost:9090 — targets, запросы и правила алертов.
- Alertmanager: http://localhost:9093 — активные алерты и silences.
- Loki: http://localhost:3100/ready — поиск логов доступен через Grafana Explore → Loki.

Порты мониторинга привязаны к localhost. Это локальный стенд: для внешнего развёртывания нужны аутентификация, TLS, секреты и sizing. Alloy читает Docker socket для обнаружения контейнеров и чтения stdout; используйте его только на доверенном Docker-хосте. Фильтр ограничивает сбор логов сервисами server/worker текущего Compose-проекта.

## Трейсы и логи

HTTP-обёртка `HTTPHandler` вокруг Echo извлекает W3C `traceparent` / `tracestate` и baggage, создаёт серверный span, учитывает итоговый HTTP status и возвращает `X-Trace-ID`. Middleware `HTTP` передаёт шаблон маршрута и записывает ошибки, сохраняя исходный контракт Echo. Обёртка снимает итоговый status после выполнения всей цепочки и централизованного error handler; рендеринг ответов остаётся в Echo. Метрики используют шаблоны маршрутов, а неизвестные URL объединяются в `unmatched`.

Загрузка создаёт бизнес-span `avatar.upload` с user ID, именем, размером и MIME. Запросы pgx создают клиентские PostgreSQL spans без SQL-параметров и текста запросов. S3-операции создают клиентские spans с `rpc.system=aws-api`, `rpc.service=S3`, `rpc.method` и `aws.s3.bucket` из semconv (без `db.*`), HTTP transport AWS SDK добавляет дочерние HTTP spans и propagation. Миграции goose выполняются до обслуживания запросов отдельно от pgx tracing.

Kafka producer записывает контекст в заголовки сообщения; consumer восстанавливает его до обработки, включая retries и DLQ. В Jaeger видна цепочка HTTP → upload → S3 / DB → Kafka publish → worker → S3 / DB. Spanmetrics в OpenTelemetry Collector экспортирует агрегаты для Jaeger Monitor (SPM). Servicegraph connector строит зависимости по spans; карта и интенсивность связей доступны на Service overview в Grafana. Связи между сервисами видны в распределённом трейсе; глобальный Jaeger Dependencies DAG требует отдельного dependency-processing job и постоянного trace storage.

Логи JSON пишутся в stdout через `slog`. Контекстные записи получают `trace_id` и `span_id`; уровень задаётся `LOG_LEVEL=DEBUG|INFO|WARN|ERROR`. Alloy передаёт их в Loki. В Grafana у логов есть ссылка TraceID → Jaeger, а у трейсов — переход к логам.

```logql
{service=~"server|worker"} | json | level="ERROR"
{service=~"server|worker"} | json | trace_id="<trace-id>"
```

User ID и trace ID остаются полями JSON и атрибутами spans, не labels Prometheus/Loki. Это ограничивает количество временных рядов. Файловые имена и user ID могут содержать персональные данные: учитывайте это при настройке доступа и retention.

## Метрики

Оба процесса обслуживают `/metrics` на отдельном внутреннем `METRICS_ADDR=:9090` (не опубликован на хост). Экспортируются:

- `http_requests_total{method,route,status}`, `http_request_duration_seconds{method,route}`: итоговый ответ, включая ошибки маршрутизации/валидации; health имеет отдельный route.
- `avatars_uploads_total{status}`, `avatars_upload_duration_seconds{status}`: все попытки, дошедшие до сервисного метода Upload, включая ошибки валидации. HTTP-отказы до Upload учитываются только в HTTP-метриках.
- `avatars_storage_bytes`, `avatars_storage_objects`: фактический размер и число объектов всего S3 bucket, включая миниатюры. API пересчитывает их раз в минуту с пагинацией; после перезапуска значения восстанавливаются из S3. При неудаче сохраняется предыдущий снимок, свежесть отражает `avatars_storage_last_success_timestamp_seconds`. Инвентаризация требует `s3:ListBucket`; для большого bucket нужен отдельный inventory pipeline. При нескольких API-репликах используйте `max`, а не `sum` этих gauges.
- `avatar_events_total{operation,topic,status}`, `avatar_event_duration_seconds{operation,topic}`: публикация, обработка (включая retries) и отправка в DLQ.
- `db_pool_*`: total/acquired/idle/max connections отдельно для каждого процесса; стандартные `go_*` и `process_*`.
- `kafka_consumergroup_lag`: глубина необработанной очереди по committed offsets, включая сообщения в обработке, из kafka-exporter. Не количество buffered сообщений клиента. До создания consumer group метрика может отсутствовать.

Prometheus хранит данные 7 дней, Loki — 7 дней; данные Grafana, Alloy и Alertmanager сохраняются в volumes. Jaeger all-in-one использует память: трейсы теряются при рестарте. Для постоянного хранения замените его конфигурацией с поддерживаемым persistent backend.

## Алерты

Prometheus отправляет в Alertmanager правила: HTTP/upload errors >10% за 5 минут, p95 HTTP/upload >5 секунд в течение 2 минут, недоступность процесса, Kafka lag >100 и устаревшая S3-инвентаризация. Доли ошибок считаются через `sum(rate(...))`, p95 — через `histogram_quantile` с агрегацией buckets по `le`.

Активные алерты доступны в UI. В `deploy/observability/alertmanager.yml` настроен локальный receiver без внешней доставки. Для отправки уведомлений добавьте свой email/webhook/Slack receiver и секреты; реквизиты не включены в репозиторий.

## Запуск вне Docker

Приложению нужны `DATABASE_URL`, `KAFKA_BROKERS`, `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`; остальные настройки — в `internal/config/config.go`. Для одновременного запуска server и worker на одном хосте задайте разные `METRICS_ADDR` (например `:9091` и `:9092`).

`OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` включает экспорт OTLP/HTTP (порт collector по умолчанию доступен только внутри Compose; опубликуйте его для локального Go-процесса). Поддерживаются стандартные OTEL exporter headers/TLS/timeout, `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_TRACES_SAMPLER` и `OTEL_TRACES_SAMPLER_ARG`. Без endpoint spans создаются локально без сетевого экспорта. В Compose sampling по умолчанию 100%; для нагрузки задайте в `.env` `OTEL_TRACES_SAMPLER=parentbased_traceidratio` и `OTEL_TRACES_SAMPLER_ARG=0.1`. Семплер явно передаётся провайдеру; поддерживаются `always_on`, `always_off`, `traceidratio` и их `parentbased_*` варианты. Некорректные имена и доли вне [0, 1] приводят к ошибке запуска. Parent-based режим сохраняет решение входящего родительского span, поэтому 10% относится к новым корневым трейсам. Traces корректно выгружаются при штатном завершении.

## Проверка

```sh
go test -race ./...
go vet ./...
docker compose config --quiet
docker compose exec prometheus promtool check config /etc/prometheus/prometheus.yml
docker compose exec prometheus promtool check rules /etc/prometheus/alerts.yml
curl -fsS http://localhost:3200/health
python3 scripts/smoke_observability.py
```

Загрузите изображение в `/web/upload`, откройте галерею и удалите аватар: проверьте HTTP и worker в одном трейсе Jaeger, связанные логи в Grafana и изменение бизнес-метрик (инвентаризация S3 обновляется в течение минуты).

## Kubernetes и Helm

Chart находится в `deploy/helm/gophprofile`. Он разворачивает API, worker и миграционный Job. PostgreSQL, Kafka, S3, ingress-controller и наблюдаемость предоставляются отдельно: состояние и мониторинг не теряются при удалении релиза приложения. Схема — [схема архитектуры](#архитектура).

### Предварительные условия

- Kubernetes 1.25+, Helm 3, CNI с поддержкой NetworkPolicy.
- Ingress controller с классом `nginx` (или переопределите class/annotations).
- Metrics Server для HPA CPU/RAM. Наличие Prometheus не заменяет Metrics Server.
- Для `serviceMonitor.enabled=true` — Prometheus Operator с ServiceMonitor CRD и Prometheus, выбирающий namespace и labels этого ресурса.
- Доступные из namespace приложения PostgreSQL, Kafka и S3 bucket. В K8s `KAFKA_AUTO_CREATE_TOPICS=false`: предварительно создайте `avatar.uploaded`, `avatar.delete`, `avatar.dlq` (по умолчанию 3 партиции на topic). Runtime Kafka-клиенту не нужны права создания topics.
- Для production — registry с образом приложения, TLS Secret для Ingress и credentials backend-сервисов. Параметры в values — примеры, а не обнаруженная конфигурация вашего кластера.

### Собрать образ

Один образ содержит `gophprofile-server`, `gophprofile-worker`, `gophprofile-migrate`; Deployment/Job выбирают нужную команду. Все бинарники запускаются с UID/GID 10001.

```sh
docker build -t registry.example.com/team/gophprofile:iter13 .
# Только при самостоятельной публикации в ваш registry:
docker push registry.example.com/team/gophprofile:iter13
```

Для kind/minikube можно собрать `gophprofile:iter13` и загрузить образ штатной командой своего локального кластера. Chart использует фиксированный tag; `latest` запрещён схемой values. Для повторяемых релизов используйте уникальный tag на commit и не перезаписывайте его.

### Namespace и секреты

```sh
kubectl apply -f deploy/kubernetes/namespace.yaml
```

Namespace `avatars` включает Pod Security Admission `restricted`. PodSecurityPolicy не используется: chart рассчитан на Kubernetes 1.25+. При другом namespace создайте/пометьте его аналогично и передайте `--namespace` Helm.

Создайте **локальный, не добавляемый в Git** файл `secrets.env` с ключами `DATABASE_URL`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`. Значения берутся у администраторов инфраструктуры. `DATABASE_URL` должен использовать TLS для удалённой БД; S3 endpoint задаётся через values. Файл `deploy/kubernetes/secret.example.yaml` показывает структуру Secret с заглушками.

```sh
chmod 600 secrets.env
kubectl -n avatars create secret generic gophprofile-secrets --from-env-file=secrets.env
```

Для production-примера создайте отдельный `gophprofile-migrations` с ключом `DATABASE_URL`, указывающим на пользователя с DDL-правами. Runtime-пользователю нужны DML-права на `avatars` и `processed_events`; DDL выполняет только Job.

```sh
# migrations.env содержит только DATABASE_URL; храните его вне репозитория.
kubectl -n avatars create secret generic gophprofile-migrations --from-env-file=/secure/path/migrations.env
```

В production chart ссылается на existing Secrets: значения не попадают в Helm values/release history. Kubernetes Secret кодирует данные, но сам по себе не обеспечивает шифрование etcd. Encryption at rest, доступ операторов к Secrets и интеграция с secret manager настраиваются в кластере. После ротации existing Secret перезапустите Deployment: env не обновляются в уже работающих контейнерах. Автоматические checksum-аннотации обновляют pod при изменении ConfigMap или chart-managed dev Secret.

### Установить или обновить

Скопируйте `values-prod.yaml` в локальный `values-local-prod.yaml` и задайте свои image, endpoints, ingress host/TLS, secret names и NetworkPolicy peers.

```sh
helm lint deploy/helm/gophprofile -f values-local-prod.yaml --strict
helm template gophprofile deploy/helm/gophprofile -n avatars \
  -f values-local-prod.yaml > /tmp/gophprofile-manifests.yaml

# Применение — отдельное действие оператора, после проверки render:
helm upgrade --install gophprofile deploy/helm/gophprofile \
  --namespace avatars -f values-local-prod.yaml \
  --set image.repository=registry.example.com/team/gophprofile \
  --set image.tag=iter13 --wait --atomic --timeout 10m
```

При использовании `--atomic` на неуспешной установке Helm удаляет release-managed ресурсы; существующие Secrets и hook prerequisites не удаляются. До первого запуска подготовьте зависимости и Secrets: pre-install Job выполняется **до** обычных ресурсов релиза. Helm `--wait` ожидает готовности приложения после успешных миграций.

Для локального K8s используется `values-dev.yaml`: один API и worker, HPA/NetworkPolicy выключены, Secret содержит только известные development credentials, миграции запускаются при старте процессов с advisory lock. Это профиль для одноразового локального стенда; зависимости всё равно нужно поднять отдельно и указать их адреса.

```sh
helm upgrade --install gophprofile deploy/helm/gophprofile \
  -n avatars-dev --create-namespace -f deploy/helm/gophprofile/values-dev.yaml \
  --wait --timeout 10m
```

`helm template` выдаёт все базовые Deployment/Service/Ingress/ConfigMap/Secret/Job/HPA/NetworkPolicy/ServiceMonitor-манифесты. Источник конфигурации один — chart; копии с разъехавшимися значениями в репозитории не поддерживаются. Для raw-манифестов используйте render с `-f values-dev.yaml`, применяйте с нужным namespace и учитывайте, что kubectl не исполняет Helm hooks и их порядок. Production-процесс установки поддерживается через Helm.

### Миграции

- Hook `pre-install,pre-upgrade` запускает отдельную команду `gophprofile-migrate`. Ей нужны только `DATABASE_URL` и `MIGRATION_TIMEOUT`; Kafka/S3 не нужны.
- Миграционный ServiceAccount (weight -20) и NetworkPolicy (weight -10) создаются перед Job (weight 0). Job не зависит от ещё не созданных ConfigMap/ServiceAccount приложения.
- Secret уже должен существовать. Комбинация `secret.create=true` и hooks запрещена; dev-профиль использует startup migrations вместо hooks.
- В K8s `MIGRATE_ON_START=false`: API/worker не конкурируют за DDL и могут работать с отдельной runtime-ролью. В Compose по умолчанию `true` для прежнего поведения.
- Goose использует PostgreSQL advisory lock, CLI ограничена 4 минутами, Job — 5 минутами. Успешный hook Job удаляется; неуспешный остаётся для диагностики до TTL (1 час) или следующего запуска.
- Нельзя выполнять два upgrade одного релиза одновременно. Миграции проектируйте обратно совместимыми с предыдущей версией, которая ещё работает во время pre-upgrade. `helm rollback` **не откатывает БД**. Деструктивные откаты схемы выполняются отдельно после backup и проверки совместимости.
- Hook ServiceAccount/NetworkPolicy сохраняются между релизами (без Secret/token) и пересоздаются `before-hook-creation`. Helm не управляет удалением таких hooks при uninstall. После удаления релиза их можно удалить явно:

```sh
helm uninstall gophprofile -n avatars
kubectl -n avatars delete serviceaccount gophprofile-migrate
kubectl -n avatars delete networkpolicy gophprofile-migrate
```

Существующие Secrets, БД, S3 и Kafka не удаляются. При удалении всего namespace его hooks удалятся вместе с ним.

### Пробы и graceful shutdown

API `/livez` проверяет только процесс, `/readyz` проверяет DB/S3/Kafka и отмену контекста. `/health` остаётся совместимым endpoint проверки зависимостей. Startup probe допускает до 5 минут запуска; outage БД не запускает liveness restart loop.

Worker публикует `/livez`, `/readyz`, `/metrics` на закрытом порту 9090. Readiness становится успешной после назначения Kafka-партиций в `Setup`; снимается при rebalance, выходе из Consume и SIGTERM. Worker без партиций остаётся живым, но не ready. Эта проба отражает участие в consumer group, а не проверку всех внешних сервисов.

API preStop даёт 5 секунд на обновление маршрутизации. Затем SIGTERM останавливает приём запросов; Echo ждёт до 15 секунд завершения активных HTTP-запросов. Отмена контекста предшествует закрытию Kafka, БД, метрик и flush трейсов. Бюджет Pod: 45 секунд API, 120 секунд worker. Worker останавливает consumer group и не подтверждает сообщение при неуспешной отправке в DLQ; повторная доставка обрабатывается существующей идемпотентностью. Kubernetes может принудительно завершить процесс после grace period, поэтому обработчики должны учитывать context cancellation.

### Масштабирование и мониторинг

HPA `autoscaling/v2` использует CPU 70% и RAM 80%, requests заданы у обоих Deployment. Scale-down стабилизирован на 5 минут. Для API production min=3/max=10, worker min=2/max=3. CPU/RAM HPA не заменяет масштабирование по Kafka lag. При текущей Range assignment число полезных worker ограничено количеством партиций в input topics; перед увеличением maxReplicas пересмотрите партиции. PDB защищает от добровольных disruptions, не от аварий узлов. `ScheduleAnyway` topology spread распределяет replicas по доступным узлам без запрета однодового dev-стенда.

Service `server` имеет именованные порты `http` (80 → 8080) и `metrics` (9090), Service `worker` — только `metrics`. Ingress направляет трафик на HTTP-порт API. ServiceMonitor выбирает оба Service по release labels и собирает `/metrics`; relabeling сохраняет `job=gophprofile-server|gophprofile-worker` для существующих запросов Grafana и алертов.

Проверьте `serviceMonitor.labels` и namespace selector в установленном Prometheus. В production-примере label `release=kube-prometheus-stack` — пример, а не универсальное значение. Сам chart не создаёт Prometheus/Grafana/Loki/Jaeger: подключите cluster stack. В production-профиле `prometheusRule.enabled=true` устанавливает PrometheusRule, а `dashboards.enabled=true` — ConfigMap с пятью Grafana-дашбордами. Их labels должны соответствовать `ruleSelector` Prometheus и настройкам dashboard sidecar Grafana. Для sidecar разрешите чтение namespace `avatars` (или `searchNamespace=ALL`) и label `grafana_dashboard=1`. ServiceAccount приложения этих прав не получает. Исходники находятся в `deploy/observability`; `make sync-observability` обновляет копии в Helm, а `make helm-check` проверяет их совпадение. Для storage gauges нескольких API используйте `max`, не `sum`.

OTLP отправляется в collector из `config.otlpEndpoint`. Логи — JSON stdout; кластерный Alloy/Fluent Bit должен собирать Kubernetes pod logs и отправлять в Loki. Compose-конфигурация Alloy с Docker socket для Kubernetes не подходит. Для совместимости dashboard-поиска перенесите label `app.kubernetes.io/component` в Loki `service=server|worker`, оставляя trace/user ID JSON-полями.

### Сетевая и pod-безопасность

NetworkPolicy разрешает вход на 8080 из namespace ingress controller и 9090 только от Prometheus pods в monitoring namespace. Egress разрешён на cluster DNS и явно заданные PostgreSQL/Kafka/S3/collector peers. Namespace и pod selectors **объединены в одном peer** — нужны оба условия. Правила применяются только к API/worker; migration Job имеет отдельные, более узкие DNS/DB-разрешения. Порты метрик не публикуются через Ingress.

Перед установкой согласуйте `networkPolicy.dependencies.*` с **реальными pod labels/namespace/портами**, а не только DNS-именами Service. Для NodeLocal DNS добавьте точный IP/port rule через `extraEgress` и `migrationExtraEgress`. NetworkPolicy не поддерживает доменные имена: для managed PostgreSQL/S3 добавьте разрешённые провайдером CIDR/порты через эти списки или используйте подходящую CNI-политику. Kafka advertised listeners должны быть доступны из pod-сети. Для Prometheus на hostNetwork и нестандартной сетевой топологии нужны дополнительные правила, согласованные с CNI.

API/worker/migration запускаются non-root, с read-only root FS, `allowPrivilegeEscalation=false`, drop ALL capabilities и RuntimeDefault seccomp; временные файлы помещаются в ограниченный `emptyDir`. ServiceAccount tokens не монтируются; Role/RoleBinding не нужны, приложение не обращается к Kubernetes API. Права человека, запускающего Helm, и доступ внешнего Prometheus Operator настраиваются отдельно.

Заголовок `X-User-ID` не является аутентификацией: для публичного production-доступа доверенный gateway должен аутентифицировать пользователя, удалить присланный клиентом заголовок и установить собственный. TLS/ACL Kafka, секреты, сертификаты S3/DB и права пользователей внешних сервисов должны соответствовать политике инфраструктуры; chart их не создаёт.

### Проверка без кластера

```sh
python3 -m venv .venv
.venv/bin/pip install -r scripts/requirements-checks.txt
# Helm должен находиться в PATH:
HELM=helm .venv/bin/python scripts/check_kubernetes.py
.venv/bin/python -m openapi_spec_validator api/openapi.yaml
make check
go test -race ./...
helm package deploy/helm/gophprofile --destination /tmp

# Интеграционная проверка образа при запущенном Docker:
docker build -t gophprofile:k8s-local-check .
python3 scripts/smoke_kubernetes_image.py
```

Проверка рендерит dev/prod, проверяет selectors, порты, probes, security и зависимости hooks; проверяет отклонение опасных values. Дополнительно проверьте render через kubeconform со схемами Kubernetes и ServiceMonitor. Image smoke-тест создаёт отдельный случайно названный Compose project без опубликованных портов, проверяет миграции, non-root/read-only запуск, OpenAPI, readiness при отключении БД и SIGTERM, затем удаляет только свои контейнеры/volumes. Эти проверки не доказывают готовность конкретного кластера: доступность registry/backends, CNI, TLS, CRD, Metrics Server и ingress controller проверяются при установке оператором.

После самостоятельного деплоя:

```sh
kubectl -n avatars get deploy,pods,svc,ingress,hpa,pdb
kubectl -n avatars get servicemonitor
kubectl -n avatars logs job/gophprofile-migrate  # если Job сохранился после ошибки
kubectl -n avatars port-forward svc/gophprofile-server 3200:80
curl -fsS http://localhost:3200/readyz
curl -fsS http://localhost:3200/openapi.yaml
```

## OpenAPI

Актуальный контракт всех API/web/health-маршрутов: [api/openapi.yaml](api/openapi.yaml), OpenAPI 3.0.3. Та же спецификация встроена в бинарник и доступна через `GET /openapi.yaml`. Её можно импортировать в Swagger Editor/UI. Описаны multipart upload, асинхронная обработка, размеры миниатюр, JPEG/PNG output, WebP originals, `X-User-ID`, JSON-ошибки и health/metrics endpoints. `/metrics` доступен на отдельном приватном порту.

Проверки: `make helm-check` (Helm + PyYAML), `make openapi-check` (openapi-spec-validator). Python-зависимости — в `scripts/requirements-checks.txt`.

## Production-защита

- **Circuit breaker** защищает runtime-операции PostgreSQL, S3 и публикацию в Kafka, включая DLQ. После `CIRCUIT_BREAKER_FAILURES=5` последовательных инфраструктурных ошибок circuit открывается на `CIRCUIT_BREAKER_OPEN_TIMEOUT=30s`. Затем допускается один half-open запрос, успешный ответ восстанавливает работу. PostgreSQL/S3 имеют независимые circuits; Kafka circuit сохраняется между reconnect worker. Автоматических повторов бизнес-записей эта обёртка не добавляет.
- Ожидаемые ошибки (404, forbidden, input validation) и отмена клиентского контекста не открывают circuit. Инфраструктурные ошибки и отказ открытого circuit становятся HTTP 503 с безопасным JSON; health возвращает только `unavailable`, без текста подключения/секретов; в health-логе сохраняются лишь имя зависимости и безопасная категория `timeout`, `canceled` или `unavailable`. Некорректный UUID обрабатывается как 400 до запроса в PostgreSQL.
- `DEPENDENCY_TIMEOUT=10s` ограничивает PostgreSQL и S3 операции, включая чтение streaming body. S3 context освобождается после чтения/закрытия body. При отмене или дедлайне результат circuit фиксируется автоматически, даже если вызывающий код не дошёл до следующего Read/Close; позднее завершение body не меняет этот результат повторно. Sarama SyncProducer не принимает context: для Kafka отдельно установлены dial/read/write/ack timeouts 5 секунд и максимум 2 внутренних повтора; `DEPENDENCY_TIMEOUT` не прерывает уже начавшийся SendMessage. Startup, health checks и фоновая S3-инвентаризация не проходят через runtime circuit.
- **Rate limiting**: один token bucket на API-процесс, `RATE_LIMIT_RPS=50`, `RATE_LIMIT_BURST=100`, постоянный объём памяти. Применяется ко всем `/api/v1/*` и `/web/*`; ответ 429 JSON содержит `Retry-After`. `/livez`, `/readyz`, `/health` и `/openapi.yaml` не ограничиваются. `RATE_LIMIT_RPS=0` отключает limiter. Лимит не использует поддельные X-Forwarded-For/X-User-ID. При масштабировании бюджет растёт с числом replicas; для общего лимита на пользователя/кластер нужен rate limiter доверенного gateway.
- На HTTP-сервере настроены header timeout 5 секунд и idle timeout 60 секунд. Прежние ограничения размера тела и security/resource limits сохраняются.

Эти настройки доступны через env (Compose/локальный Go) и `config.rateLimitRPS`, `rateLimitBurst`, `circuitBreakerFailures`, `circuitBreakerOpenTimeout`, `dependencyTimeout` в Helm values. Варианты конфигурации валидируются при запуске; ошибки настройки не включают бесконечные/отрицательные лимиты.

### Kubernetes-дашборд и алерты

`Gophprofile · Kubernetes` показывает desired/available replicas, HPA current/desired replicas, pod readiness/restarts, CPU/RAM по pod, запросы по API-репликам, circuit state, rate-limit rejections и ready nodes. Переменные `namespace`, `app` (Helm fullname) и Prometheus datasource позволяют выбрать окружение. Для Kubernetes-панелей нужны **kube-state-metrics** и kubelet/cAdvisor scrape, например из kube-prometheus-stack; данные процесса Go сами по себе не отражают состояние кластера. В остальных дашбордах Prometheus datasource имеет UID `prometheus`; настройте такой UID или адаптируйте provisioning вашей Grafana.

В Helm упакованы 12 правил: прежние ошибки/latency/availability/lag/storage freshness, открытый circuit, высокий rate-limit rejection rate и Kubernetes replicas/restarts/HPA max. Пробы и OpenAPI исключены из RED-расчётов. App-правила ограничены namespace релиза; Kafka lag использует настроенный consumer group. Уведомления доставляет внешний Alertmanager, получателя нужно настроить в инфраструктуре мониторинга.

## Проверка критериев приёмки

Локально проверяются код/race, OpenAPI, Helm/render/schema, правила Prometheus, а также Docker image smoke. Smoke запускает **свой** изолированный Compose project, проверяет миграции, non-root/read-only запуск, upload/миниатюры/S3 streaming, HTTP 429, открытие и восстановление DB circuit, независимость liveness от БД и SIGTERM с exit code 0; затем удаляет только свои ресурсы. Это **не свидетельство** работы Ingress/HPA/CNI в Kubernetes.

После самостоятельной установки в тестовый кластер доступен read-only сценарий:

```sh
# Нужен только для аутентификации к Grafana; не передавайте token в аргументах CLI.
# GRAFANA_TOKEN берётся из вашего локального secret manager/окружения.
python3 scripts/check_kubernetes_acceptance.py \
  --context YOUR_EXPLICIT_TEST_CONTEXT --namespace avatars --release gophprofile \
  --ingress-url https://avatars.example.com \
  --prometheus-url http://localhost:9090 --grafana-url http://localhost:3000
```

Сценарий не применяет/масштабирует ресурсы и не использует текущий context по умолчанию. Он проверяет реальные Deployment/Pod/HPA, readiness, targets Prometheus для всех replicas, наличие kube-state-metrics/cAdvisor, dashboard/rules и распределение ограниченного GET-трафика через Ingress по минимум двум API replicas. Prometheus/Grafana URL можно получить через локальные port-forward. Для подтверждения реального scale-up запишите исходное число API replicas, подайте контролируемую нагрузку в тестовом окружении и повторите команду с `--require-scale-up-from N`. Без этого HPA scale-up явно отмечается как **не проверенный**. Наличие HPA и активность Metrics Server не доказывают автомасштабирование под нагрузкой.

Оставшиеся поведенческие проверки выполняются оператором **в изолированном тестовом кластере**, не в production:

1. **HPA**: на валидной нагрузке получить рост replicas и событие `SuccessfulRescale`; после прекращения нагрузки дождаться scale-down с учётом 300-секундного stabilization window. Проверить CPU/RAM targets и доступность сервиса в процессе. Не использовать только `/livez` как модель реальной нагрузки; limiter тоже влияет на CPU.
2. **NetworkPolicy**: из временного pod вне ingress namespace запрос к API:8080 должен завершиться сетевым timeout; из ingress namespace — пройти. Метрики:9090 должны быть доступны из monitoring namespace с labels Prometheus и недоступны из обычного pod. Из app pod должны проходить DNS/DB/S3/Kafka/OTLP и блокироваться соединения с отдельным контрольным HTTP pod, не входящим в разрешённые peers. Один лишь YAML не проверяет CNI; для теста нужны существующие разрешённый и запрещённый адреса и ограниченные timeouts, а не запуск команд на production workloads.
3. **Graceful shutdown под нагрузкой**: во время загрузки/скачивания и обработки Kafka-событий завершить тестовый pod; новые HTTP-запросы идут на оставшиеся replicas, завершённые операции не теряются, необработанные сообщения доставляются повторно, процесс укладывается в grace period без SIGKILL. Локальный тест exit code 0 покрывает штатное завершение, но не заменяет этот сценарий.
4. **Мониторинг/безопасность**: проверить targets и Grafana на реальных данных, доставку тестового alert, namespace/pod selectors CNI, сертификаты и доверенный gateway для X-User-ID. Проверять значения Secret в выводе/логах не требуется.

До выполнения этих кластерных сценариев критерии «реальный scale-up/scale-down», «Ingress/LB в Kubernetes», «NetworkPolicy реально блокирует трафик» и «shutdown in-flight без потерь» остаются открытыми. Никакой деплой или обращение к Kubernetes-контексту не выполняется автоматически локальными проверками.

## Архитектура

```mermaid
flowchart TB
    Client --> Gateway[Ingress controller · TLS / auth gateway]
    subgraph Namespace[Namespace avatars · Pod Security restricted]
        Ingress --> HTTP[Service server · 80 → 8080]
        HTTP --> API[Deployment API replicas · rate limiter]
        HPA[HPA CPU/RAM] -. scale .-> API
        HPA -. scale .-> Worker[Deployment worker replicas]
        PDB[PDB / topology spread] -.-> API
        Config[ConfigMap + runtime Secret] -. env .-> API
        Config -. env .-> Worker
        MigrationSecret[DDL Secret] --> Job[pre-install/pre-upgrade migration Job]
        SA[ServiceAccounts · no API tokens] -.-> API
        SA -.-> Worker
        Policy[NetworkPolicy] -. restrict .-> API
        Policy -. restrict .-> Worker
        Monitor[ServiceMonitor] --> Metrics[Metrics Services · 9090]
        Metrics --> API
        Metrics --> Worker
        Dashboards[Grafana dashboard ConfigMap]
        Rules[PrometheusRule]
    end
    Gateway --> Ingress
    MetricsServer[Metrics Server] --> HPA
    API --> Breakers[Circuit breakers · PostgreSQL / S3 / Kafka]
    Worker --> Breakers
    Breakers --> PostgreSQL[(PostgreSQL)]
    Breakers --> S3[(S3 / MinIO)]
    Breakers --> Kafka[Kafka + DLQ]
    Kafka --> Worker
    Job --> PostgreSQL
    Prometheus[Prometheus Operator / Prometheus] -. discovers .-> Monitor
    Rules --> Prometheus
    Prometheus --> Grafana
    Dashboards --> Grafana
    StateMetrics[kube-state-metrics + kubelet/cAdvisor] --> Prometheus
    API --> OTLP[OTel Collector → Jaeger]
    Worker --> OTLP
    Logs[JSON stdout · trace ID] --> Alloy[Cluster Alloy / Fluent Bit → Loki]
    OTLP --> Grafana
    Alloy --> Grafana
```
