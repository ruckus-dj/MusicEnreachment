# Планы

- `todo/` — согласованные, достаточно декомпозированные этапы: готовые к
  реализации или уже выполняемые.
- `to-decompose/` — будущие области и сохранённые решения, которые нельзя брать
  в реализацию без повторной проработки и разбиения на короткие понятные этапы.
- `done/` — завершённые планы. Для плана 19 основание закрытия —
  отдельное решение владельца от 30.12.2026 без повторной приёмки.

## Формат новых планов

- В шапке — статус, цель и ссылка на требования. При закрытии добавить дату,
  результат приёмки и ссылку на отчёт.
- Этапы нумеровать `M01`, `M02` и далее. Приоритет указывать отдельно от номера.
  Условия и результаты диагностики отделять от задач.
- Задачи оформлять как `- [ ]`, выполненные отмечать `- [x]`. В конце этапа
  оставить отдельный пункт `- [ ] **Приёмка:**` с проверяемым результатом.
- Последний этап — итоговая проверка, независимая приёмка и обновление индекса.

## Текущий статус

- [Сократить полный локальный прогон тестов до 60 секунд](todo/test-runtime-budget.md)
  — открыта 30.12.2026. Цель общая для Go, frontend и tools.

- [План 20. Предметная модель, провайдеры и сопоставление](to-decompose/20-domain-and-matching.md)
  — в работе. [Матрица приёмки плана 20](../reports/20-acceptance.md) ·
  [Повторная проверка](../reports/20-review-710d04d8.md) · [Журнал решений](to-decompose/domain-and-matching.md).

Из плана 16 в [необязательную проработку](to-decompose/plan16-four-vs-two-slots-q99.md)
вынесено сравнение задержки читающего API при четырёх и двух слотах подготовки.

Группировка, сопоставление, файловая публикация и основной интерфейс завершены
планами 11–14.
Конфликты уровней
пути вынесены владельцем в
[отдельную проработку](to-decompose/publication-path-level-conflicts.md),
не готовый implementation plan. Автоматический расчёт громкости также
остаётся в [отдельной проработке](to-decompose/replaygain-r128.md).

## Завершено

- [План 19. Входящие и поиск пропущенных изданий MusicBrainz](done/19-incoming-matching-recovery.md)
  — закрыт 30.12.2026 по решению владельца без повторной приёмки.
  [Результаты по этапам и ограничения](../reports/19-incoming-matching-recovery.md).

- [Фоновые задачи: актуальное состояние, узкие блокировки и диагностика](done/background-tasks-current-state-and-diagnostics.md)
  — закрыт по [отчёту о реализации и проверке](../reports/background-tasks-current-state-and-diagnostics.md),
  независимому ревью и дополняющей холодной приёмке плана 18. Живой прогон не
  покрывал все семейства задач; проверка Windows ограничена кросс-компиляцией.

- [План 18: файлы по путям, понятные ошибки и завершение фонового прогона](done/18-path-based-files-and-background-failures.md) —
  [холодная приёмка на основном стенде](../reports/plan18-cold-acceptance.md)
  и [тайминги](../reports/plan18-cold-timings.md) для `c4cf0043`.

- [План 17: версии данных MusicBrainz и перепубликация](done/17-versioned-musicbrainz-data-and-republication.md)
  — M01–M06, [приёмка на штатном стенде и замеры](../reports/plan17-musicbrainz-acceptance-2026-12-06.md).

- [План 16: ускорение фоновой обработки и живые обновления экранов](done/16-background-pipeline-and-live-updates.md)
  — реализованный объём закрыт владельцем; исходный критерий T12 по q99
  читающего API не пройден.

- [План 15: перенос UI с одинаковым поведением](done/15-ui-copy-behavior-parity.md)
  — подключение одного UI к демо-данным и к данным приложения.

- [План 14: двухэтапное автоматическое сопоставление](done/14-two-stage-automatic-matching.md)
  — T01–T06, независимое ревью, штатный `task verify`, проверка стенда
  и полный [GitHub CI](https://github.com/ruckus-dj/MusicEnreachment/actions/runs/45018404299)
  для `ed40ed81` — success.
  [Результаты и ограничения](../reports/plan14-local-recovery-verification.md).

- [План 13: основной интерфейс по утверждённому дизайну](done/13-main-interface-design-parity.md)
  — COMPLETE: независимое ревью, браузерная приёмка и полный GitHub CI
  `44194132002` для `244591c1` — success.
  [Свидетельства и ограничения](../reports/2026-11-18-plan13-browser-parity.md).

- [План 12: файловая публикация](done/12-file-publication.md)
  — COMPLETE (2026-10-26): согласованный scope, независимое review/приёмка,
  полный локальный gate и полный GitHub CI `40309451470` для `dad27f9` — success.
  Реальные AAC/ALAC, metadata/artwork и прежние runtime/Navidrome свидетельства
  с явными границами — в
  [итоговом отчёте](../reports/plan12-final-acceptance-2026-10-26.md).

- [План 11: группировка входящих и автоматическое сопоставление](done/11-incoming-grouping-and-automatic-matching.md)
  — COMPLETE (2026-10-15): M01–M10, `task verify`, независимое review и browser
  desktop/mobile light/dark; полный GitHub CI `38700046349` для `387adff` — success.
  [Свидетельства и ограничения](../reports/plan11-acceptance-2026-10-15.md).

- [План 10: реализация staged source analysis](done/10-staged-source-analysis.md)
  — COMPLETE (2026-10-09): I01–I12 завершены, согласованная приёмка завершена;
  итоговый GitHub CI run `37917622804` для `7a43da732b241f53b9ef3b9718756623a3312e09`
  полностью зелёный. Runtime/browser свидетельства и ограничения указаны в плане
  и датированных отчётах.

- [План 09: проектирование staged source analysis](done/09-staged-source-analysis-design.md)
  — COMPLETE (2026-10-08): документационная проработка D01–D06 и независимое ревью;
  контракт D03–D05 и implementation plan одобрены владельцем
  ([отчёт](../reports/plan09-independent-review-2026-10-08.md)). На дату завершения
  плана 09 приложение ещё не было реализовано; позднее реализация завершена планом 10.

- [План 08: согласование Settings и Setup с дизайном](done/08-settings-and-setup-design-corrections.md)
  — COMPLETE (2026-10-08): C01–C08, полный `task verify`, реальные Setup/move,
  browser UX и [независимая приёмка](../reports/plan08-independent-review-2026-10-08.md).
  Binary provenance и платформенные/browser ограничения раскрыты в отчётах.

- [План 07: автоматический поэтапный анализ](done/07-automatic-source-analysis.md)
  — COMPLETE (2026-10-07): полный `task verify`, реальный PostgreSQL/River прогон
  и [независимая приёмка](../reports/plan07-independent-review-2026-10-07.md).
  Ограничения платформ и runtime evidence указаны в отчётах.
- `done/06-done-plans-audit-corrections.md` — A01–A09 исправлены; независимый
  `task verify` завершился с кодом 0, реальный ручной сценарий и полный native
  CI `37153819171` прошли. Ограничения UNC/SMB и доказательств указаны в
  независимом [отчёте приёмки](../reports/plan06-independent-review-2026-10-04.md).
- `done/03-source-inventory-first-slice.md` — все 10 этапов реализованы;
  независимый проверяющий повторил `task verify` с кодом 0 и сопоставил девять
  критериев готовности с кодом, миграциями, тестами и живым UI.
