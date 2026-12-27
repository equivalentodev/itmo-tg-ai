# Эксперимент по маршрутизации ЛР3

Модель — nvidia/nemotron-3.5-lightning:free. Набор — docs/evaluation/lab3-routing.json.
Время — 2026-10-12T09:00:00+03:00 (Europe/Moscow). Router temperature=0, специалисты temperature=0.0.

| ID | Запрос | Ожидание | Факт | Confidence | MCP | мс | Вход / выход | Код |
|---|---|---|---|---:|---|---:|---:|---|
| schedule_1 | Какие пары у меня завтра? | schedule | schedule | 0.90 | get_schedule | 223939 | 3709 / 3016 |  |
| schedule_2 | Напомни в пятницу в 17:00 отправить лабораторную. | schedule | schedule | 0.95 |  | 14672 | 1902 / 1638 |  |
| schedule_3 | Когда сегодня начинается первая пара? | schedule | schedule | 1.00 | get_schedule | 20133 | 3653 / 1093 |  |
| schedule_4 | Покажи расписание занятий на эту неделю. | schedule | schedule | 1.00 |  | 11048 | 2590 / 1419 |  |
| knowledge_1 | По учебным материалам объясни назначение MCP. | knowledge | knowledge | 1.00 | search_materials | 15961 | 3403 / 1329 |  |
| knowledge_2 | Найди в материалах определение контекстного окна. | knowledge | error | — |  | 18350 | — | rate_limit |
| knowledge_3 | Какие правила в конспекте относятся к структурированному выводу? | knowledge | error | — |  | 18379 | — | rate_limit |
| knowledge_4 | Составь краткое объяснение идемпотентности по учебным документам. | knowledge | error | — |  | 18360 | — | rate_limit |
| lifestyle_1 | Какая сейчас погода в моём городе? | lifestyle | error | — |  | 18430 | — | rate_limit |
| lifestyle_2 | Стоит ли сегодня брать зонт? | lifestyle | error | — |  | 18369 | — | rate_limit |
| lifestyle_3 | Сильный ли сейчас ветер? | lifestyle | error | — |  | 78263 | — | timeout |
| lifestyle_4 | Как одеться с учётом текущей погоды? | lifestyle | error | — |  | 158593 | — | rate_limit |
| clarify_1 | Подготовь меня к завтрашнему дню. | clarify | error | — |  | 78436 | — | timeout |
| clarify_2 | Сделай что-нибудь полезное. | clarify | error | — |  | 246010 | — | timeout |
| clarify_3 | Расскажи, что для меня важно сегодня. | clarify | error | — |  | 44340 | — | rate_limit |

Точность на этом прогоне — **5/15 (33.3%)**.
Целевой порог — 12/15. Достигнут — false.
