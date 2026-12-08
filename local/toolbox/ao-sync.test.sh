#!/usr/bin/env bash
# Тест гейта frontend-typecheck в ao-sync.sh.
# Ловит класс «merge перестроил файл по апстриму и потерял часть fork-дельты»
# (инцидент 2026-10-10: ProjectAgentRoleHeader is not defined — потерянный
# импорт доехал до собранного .app, потому что tsc в синке не гонялся).
set -euo pipefail

sync="$(cd "$(dirname "$0")" && pwd)/ao-sync.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# 1. Гейт определён И вызывается (одна только мёртвая функция — тоже провал).
[ "$(grep -c 'gate_frontend_typecheck' "$sync")" -ge 2 ] || {
	echo "!! ao-sync.sh не содержит (или не вызывает) gate_frontend_typecheck" >&2
	exit 1
}

# 2. Тело функции действительно падает на дереве с TS-ошибкой.
#    Извлекаем функцию и исполняем её против tmp-репо с фейковым npm.
mkdir -p "$tmp/frontend"
printf '%s\n' '{"scripts":{"typecheck":"./tsc-fake"}}' > "$tmp/frontend/package.json"
printf '%s\n' '#!/bin/sh' 'exit 0' > "$tmp/frontend/tsc-fake"
chmod +x "$tmp/frontend/tsc-fake"
sed -n '/^gate_frontend_typecheck()/,/^}/p' "$sync" > "$tmp/gate.sh"
[ -s "$tmp/gate.sh" ] || { echo "!! функция gate_frontend_typecheck не извлекается из ao-sync.sh" >&2; exit 1; }

# зелёный случай: typecheck проходит — гейт пропускает.
# REPO_ROOT/TS_LOG потребляет извлечённая функция — для shellcheck они «unused».
# shellcheck disable=SC1091,SC2034
( source "$tmp/gate.sh"; REPO_ROOT="$tmp" TS_LOG="$tmp/tsc.log"; gate_frontend_typecheck )

# красный случай: typecheck падает (симуляция потерянного импорта) — гейт обязан упасть.
printf '%s\n' '#!/bin/sh' 'echo "src/x.tsx(207,6): error TS2304: Cannot find name '"'"'ProjectAgentRoleHeader'"'"'."' 'exit 2' > "$tmp/frontend/tsc-fake"
# shellcheck disable=SC1091,SC2034
if ( source "$tmp/gate.sh"; REPO_ROOT="$tmp" TS_LOG="$tmp/tsc.log"; gate_frontend_typecheck ) >/dev/null 2>&1; then
	echo "!! гейт пропустил дерево с TS-ошибкой — потери при синке остаются незамеченными" >&2
	exit 1
fi

# 3. Сообщение вызывающего кода упоминает потерю fork-дельты (иначе инцидент
#    снова придётся диагностировать с нуля).
grep -q 'fork-дельты' "$sync" || {
	echo "!! ao-sync.sh не объясняет при падении гейта, что искать потерю fork-дельты" >&2
	exit 1
}

# 4. Классификатор fixes-only (политика 2026-10-21 «из апстрима только
#    багфиксы»): типизированные fix — take, остальное — skip; леджер на месте.
grep -q 'fixes-only' "$sync" || { echo "!! ao-sync.sh не содержит режим fixes-only" >&2; exit 1; }
grep -q 'ao-upstream-ledger.txt' "$sync" || { echo "!! ao-sync.sh не работает с леджером ao-upstream-ledger.txt" >&2; exit 1; }
sed -n '/^classify_upstream_subject()/,/^}/p' "$sync" > "$tmp/cls.sh"
[ -s "$tmp/cls.sh" ] || { echo "!! classify_upstream_subject не извлекается из ao-sync.sh" >&2; exit 1; }
(
	# shellcheck disable=SC1090
	source "$tmp/cls.sh"
	[ "$(classify_upstream_subject "fix(cloud): wait for the user (#6961)")" = "take" ] || exit 1
	[ "$(classify_upstream_subject "fix: plain polish (#6980)")" = "take" ] || exit 1
	[ "$(classify_upstream_subject "feat(mobile): files screen (#6922)")" = "skip" ] || exit 1
	[ "$(classify_upstream_subject "chore(sync): merge origin/main 2026-10-21")" = "skip" ] || exit 1
	[ "$(classify_upstream_subject "fixup: not a typed fix")" = "skip" ] || exit 1
	[ "$(classify_upstream_subject "perf(api): speed up list")" = "skip" ] || exit 1
) || { echo "!! classify_upstream_subject классифицирует неверно" >&2; exit 1; }

# 4b. Пик, все пути которого отсутствуют в форке и среди них есть модификация,
#     скипается автоматически (класс инцидента nightly 2026-10-31..11-05:
#     пять красных прогонов на cherry-pick фикса в выпиленный модуль
#     апдейтера). Чистые добавления и пики по существующим путям НЕ скипаются.
sed -n '/^pick_paths_absent_in_fork()/,/^}/p' "$sync" > "$tmp/absent.sh"
[ -s "$tmp/absent.sh" ] || { echo "!! pick_paths_absent_in_fork не извлекается из ao-sync.sh" >&2; exit 1; }
git init -q "$tmp/up"
printf 'k\n' > "$tmp/up/keeper.txt"
mkdir -p "$tmp/up/gone"
printf 'x\n' > "$tmp/up/gone/old.swift"
git -C "$tmp/up" add -A
git -C "$tmp/up" -c user.name=t -c user.email=t@t commit -qm base
printf 'y\n' > "$tmp/up/gone/old.swift"
git -C "$tmp/up" add -A
git -C "$tmp/up" -c user.name=t -c user.email=t@t commit -qm touch-gone
absent_sha="$(git -C "$tmp/up" rev-parse HEAD)"
mkdir -p "$tmp/up/fresh"
printf 'n\n' > "$tmp/up/fresh/new.txt"
git -C "$tmp/up" add -A
git -C "$tmp/up" -c user.name=t -c user.email=t@t commit -qm add-new
addonly_sha="$(git -C "$tmp/up" rev-parse HEAD)"
printf 'k2\n' > "$tmp/up/keeper.txt"
git -C "$tmp/up" add -A
git -C "$tmp/up" -c user.name=t -c user.email=t@t commit -qm touch-keeper
present_sha="$(git -C "$tmp/up" rev-parse HEAD)"
# зеркало форка: keeper.txt есть, gone/ и fresh/ отсутствуют
mkdir -p "$tmp/fork"
printf 'k\n' > "$tmp/fork/keeper.txt"
(
	cd "$tmp/up"
	# shellcheck disable=SC1090,SC2034
	source "$tmp/absent.sh"
	REPO_ROOT="$tmp/fork"
	pick_paths_absent_in_fork "$absent_sha" || exit 1
	if pick_paths_absent_in_fork "$addonly_sha" || pick_paths_absent_in_fork "$present_sha"; then
		exit 1
	fi
) || { echo "!! pick_paths_absent_in_fork классифицирует неверно" >&2; exit 1; }

# 5. Инварианты канонизации fork-миграций (класс инцидента 2026-10-21: в
#    CANONICAL_LIST фиксера не хватало записи — settle выдал «канон» и
#    переименовал уже применённую живой БД миграцию, раннер повторил SQL,
#    демон не стартовал). Канон миграции = номер её первой публикации;
#    применённые живыми БД миграции не переименовываются никогда.
root="$(cd "$(dirname "$0")/../.." && pwd)"
reserved="$root/backend/internal/storage/sqlite/migrate_fork_reserved_range_test.go"
migdir="$root/backend/internal/storage/sqlite/migrations"
if [ ! -f "$reserved" ]; then
	echo "!! (5) $reserved не найден — инварианты канонизации гонять только в форке" >&2
	exit 1
fi
fork_suffixes="$(sed -n '/var forkLocalMigrations = \[\]string{/,/^}/p' "$reserved" | grep -oE '"[a-zA-Z_0-9]+"' | tr -d '"' | sort -u || true)"
fixer="$(cd "$(dirname "$0")" && pwd)/ao-fix-migration-collision.sh"
canon_list="$(sed -n '/^CANONICAL_LIST="/,/^"$/p' "$fixer" | sed 's/^CANONICAL_LIST="//; s/"$//' | grep -E '^[a-zA-Z_0-9]+:[0-9]+$' || true)"
[ -n "$fork_suffixes" ] || { echo "!! (5) forkLocalMigrations пуст — вне форка это ожидаемо, здесь нет" >&2; exit 1; }
[ -n "$canon_list" ] || { echo "!! (5) CANONICAL_LIST в ao-fix-migration-collision.sh пуст или не читается" >&2; exit 1; }

inv_fail=""
for s in $fork_suffixes; do
	entry="$(printf '%s\n' "$canon_list" | grep -E "^$s:" | cut -d: -f2 || true)"
	if [ -z "$entry" ]; then
		inv_fail="$inv_fail
  в CANONICAL_LIST нет записи для '$s' (settle авто-присвоит и, возможно, переименует применённое)"
		continue
	fi
	if [ ! -f "$migdir/${entry}_${s}.sql" ]; then
		inv_fail="$inv_fail
  канон '$s' = $entry, но файла ${entry}_${s}.sql нет — settle захочет переименовать применённую миграцию"
	fi
done
for e in $canon_list; do
	s="${e%%:*}"
	printf '%s\n' "$fork_suffixes" | grep -qx "$s" || inv_fail="$inv_fail
  CANONICAL_LIST содержит '$s', которого нет в forkLocalMigrations (протухшая запись)"
done
[ -z "$inv_fail" ] || {
	echo "!! (5) инварианты канонизации миграций нарушены:$inv_fail" >&2
	exit 1
}

# 6. sqlc-гейт (найдено 2026-12-08). Гейт решал «меняла ли дельта queries/» через
#    `git diff origin/main...HEAD`. После переписывания истории апстрима у fork/main
#    и origin/main нет общего предка: git падал с «no merge base», конвейер глотал
#    ошибку, и regen sqlc молча не запускался. Теперь входы sqlc (запросы, схема,
#    конфиг — то, что читает `sqlc generate`) сравниваются с backup-тегом синка:
#    общие предки не нужны, а ошибка git — падение, а не «нет изменений».
[ "$(grep -c 'sqlc_inputs_changed' "$sync")" -ge 2 ] || {
	echo "!! ao-sync.sh не содержит (или не вызывает) sqlc_inputs_changed" >&2
	exit 1
}
sed -n '/^sqlc_inputs_changed()/,/^}/p' "$sync" > "$tmp/sqlc.sh"
[ -s "$tmp/sqlc.sh" ] || { echo "!! sqlc_inputs_changed не извлекается из ao-sync.sh" >&2; exit 1; }
! grep -q '\.\.\.' "$tmp/sqlc.sh" || {
	echo "!! sqlc_inputs_changed сравнивает через merge-base (три точки): общего предка с origin/main нет, гейт мёртв" >&2
	exit 1
}
git init -q "$tmp/sq"
(
	cd "$tmp/sq"
	git config user.email test@example.com
	git config user.name test
	mkdir -p backend/internal/storage/sqlite/queries backend/internal/storage/sqlite/gen
	printf 'select 1;\n' > backend/internal/storage/sqlite/queries/a.sql
	git add -A
	git commit -qm base
	git tag backup/pre-sync-SQLC
	# shellcheck disable=SC1090
	source "$tmp/sqlc.sh"
	[ -z "$(sqlc_inputs_changed backup/pre-sync-SQLC)" ] || exit 1 # без правок входов — пусто
	printf 'select 2;\n' >> backend/internal/storage/sqlite/queries/a.sql
	git commit -qam touch-queries
	sqlc_inputs_changed backup/pre-sync-SQLC | grep -qx 'backend/internal/storage/sqlite/queries/a.sql' || exit 1
	mkdir -p backend/internal/storage/sqlite/migrations
	printf 'create table t(x);\n' > backend/internal/storage/sqlite/migrations/0001_t.sql
	printf 'schema: x\n' > backend/sqlc.yaml
	git add -A
	git commit -qm touch-schema-and-config
	out="$(sqlc_inputs_changed backup/pre-sync-SQLC)"
	printf '%s\n' "$out" | grep -qx 'backend/internal/storage/sqlite/migrations/0001_t.sql' || exit 1
	printf '%s\n' "$out" | grep -qx 'backend/sqlc.yaml' || exit 1
	if sqlc_inputs_changed no-such-tag >/dev/null 2>&1; then exit 1; fi # ошибка git — ненулевой код
) || {
	echo "!! sqlc-гейт решает неверно (пусто без правок / видит queries, схему и конфиг / падает на неверном base)" >&2
	exit 1
}

echo "ao-sync.test.sh: OK"
