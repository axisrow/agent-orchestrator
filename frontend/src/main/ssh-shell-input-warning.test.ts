import { expect, it } from "vitest";
import { APP_LOCALES } from "../shared/ui-locale";
import { shellInputWarning } from "./ssh-shell-input-warning";
it("names the exact selected remote target with a localized native warning and default Cancel", () => {
	const target = { host: "192.0.2.10", port: 22, user: "fixture", profile: "windows-pilot" as const };
	for (const locale of APP_LOCALES) {
		const notice = shellInputWarning(locale, target);
		expect(notice.message).toBe("fixture@192.0.2.10:22");
		expect(notice.type).toBe("warning");
		expect(notice.defaultId).toBe(0);
		expect(notice.cancelId).toBe(0);
		expect(notice.buttons).toHaveLength(2);
		expect(notice.detail).toContain("60");
	}
	expect(shellInputWarning("ru",target).buttons).toEqual(["Отмена","Разрешить ввод"]);
});
