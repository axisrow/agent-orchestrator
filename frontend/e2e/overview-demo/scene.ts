import type { WorkspaceSession, WorkspaceSummary } from "../../src/renderer/types/workspace";

const projects = [
	"Карты",
	"Аналитика",
	"Доставка",
	"Каталог",
	"Сборка",
	"Алерты",
	"Дизайн",
	"События",
	"Облако",
	"Данные",
];

const tasks = [
	"Поиск адресов|Импорт маршрутов|Слои карты|Права на геоданные|Масштабирование|Тайлы без сети|Кэш координат|Фильтр по региону|Экспорт треков|Стили меток",
	"Отчёт за неделю|Формат выгрузки|Воронка продаж|Фильтр по дате|Точность метрик|Сегменты аудитории|График выручки|Поиск аномалий|Сводная таблица|Скорость отчёта",
	"Окна доставки|Подтверждение заказа|Загрузка курьеров|Журнал событий|Поиск склада|Расчёт тарифа|Печать накладных|Тест маршрутов|Зоны покрытия|Срок возврата",
	"Карточки товаров|Поля каталога|Похожие товары|Сортировка цен|Обложки|Остатки|Поисковые подсказки|Метки скидок|Пагинация|Фото товаров",
	"Очередь сборок|Выбор платформы|Время тестов|Образ приложения|Публикация отчёта|Сборка пакета|Запуск линтера|Архив сборки|Проверка версий|Кэш зависимостей",
	"Статус сервиса|Канал оповещений|Задержка доставки|Тихие часы|Группировка ошибок|История событий|Маршрут дежурного|Сводка сбоев|Повтор уведомлений|Порог ошибок",
	"Палитра|Контраст кнопок|Поля форм|Набор иконок|Мобильное меню|Тёмная тема|Панель поиска|Клавиатура|Подсказки|Проверка шрифтов",
	"Буфер событий|Схема сообщения|Повтор отправки|Сброс очереди|Порядок доставки|Синхронизация|Пакетный импорт|Тест вебхуков|Обработка дублей|Подписки",
	"Загрузка файлов|Лимиты хранилища|Сжатие данных|Время отклика|Выбор региона|Доступ к папкам|Квоты проектов|Снимки дисков|Миграция файлов|Резервная копия",
	"Индекс заказов|Правила очистки|Новые столбцы|Сравнение версий|Проверка CSV|Перенос таблиц|Удаление дублей|Сверка итогов|История изменений|Словарь полей",
];

export function snapshot(step: number): WorkspaceSummary[] {
	const now = new Date().toISOString();
	return projects.map((name, project) => {
		const id = `project-${project + 1}`;
		const sessions = tasks[project].split("|").map((title, index): WorkspaceSession => {
			const n = project * 10 + index;
			// Shift the pattern across projects while keeping the same final totals.
			const slot = (index + 3 * project) % 10;
			const settled = project < step;
			const waiting = settled && (slot === 1 || (project === 0 && slot === 3) || (project === 1 && slot === 5));
			const idle = settled && (slot === 4 || (slot === 6 && project < 8));
			const exited = settled && slot === 8 && project < 8;
			const activity = waiting
				? n % 3 === 0
					? "waiting_input"
					: "blocked"
				: idle
					? "idle"
					: exited
						? "exited"
						: "active";
			const reviewing = slot === 1 && !settled;
			const review = slot === 3 ? "changes_requested" : slot === 5 ? "review_required" : "approved";
			const draft = slot === 7;
			const failing = slot === 2;
			const number = 400 + n;
			const hasPR = step >= 0 && ![0, 6, 9].includes(slot);
			const ready = hasPR && !reviewing && !draft && !failing && review === "approved";
			return {
				id: `worker-${n + 1}`,
				kind: "worker",
				workspaceId: id,
				workspaceName: name,
				title: `${String(n + 1).padStart(3, "0")} · ${title}`,
				provider: "codex",
				status: waiting ? "needs_input" : exited ? "exited" : idle ? "idle" : "working",
				activity: { state: activity, lastActivityAt: now },
				updatedAt: now,
				kanbanColumn: !hasPR ? "building" : ready ? "ready" : slot === 5 ? "needs_review" : "validating",
				displayStatus: hasPR && reviewing ? "Reviewing" : undefined,
				prs: hasPR
					? [
							{
								number,
								url: `https://example.invalid/${id}/pull/${number}`,
								state: draft ? "draft" : exited ? "merged" : "open",
								ci: failing ? "failing" : draft ? "pending" : "passing",
								review: reviewing || draft ? "none" : review,
								mergeability: ready ? "mergeable" : "blocked",
								reviewComments: false,
								updatedAt: now,
							},
						]
					: [],
			};
		});
		return { id, name, path: `/demo/${id}`, type: "main", sessions };
	});
}
