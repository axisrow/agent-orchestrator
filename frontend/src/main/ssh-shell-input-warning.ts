import type { SshTarget } from "../shared/host-snapshot";
import type { AppLocale } from "../shared/ui-locale";

// Trusted, local native dialog strings. Never accept warning text from the renderer.
const messages: Record<AppLocale, readonly [string, string, string, string]> = {
	en: ["Enable remote shell input?", "Typed or pasted commands will run on this remote host as the selected user. One connection, at most 60 minutes. Only enable if you trust this host.", "Cancel", "Enable input"],
	ru: ["Разрешить ввод в удаленный терминал?", "Введенные или вставленные команды будут выполнены на этом удаленном хосте от имени выбранного пользователя. Одно подключение, не более 60 минут. Разрешайте ввод только на доверенном хосте.", "Отмена", "Разрешить ввод"],
	"zh-CN": ["允许远程终端输入？", "输入或粘贴的命令将以所选用户身份在此远程主机上运行。仅一次连接，最长 60 分钟。仅在信任此主机时启用。", "取消", "允许输入"],
	ja: ["リモートシェルへの入力を許可しますか？", "入力または貼り付けたコマンドは、選択したユーザーとしてこのリモートホストで実行されます。接続は1回、最大60分です。信頼できるホストでのみ許可してください。", "キャンセル", "入力を許可"],
	ko: ["원격 셸 입력을 허용할까요?", "입력하거나 붙여넣은 명령은 선택한 사용자로 이 원격 호스트에서 실행됩니다. 한 번의 연결, 최대 60분입니다. 신뢰하는 호스트에서만 허용하세요.", "취소", "입력 허용"],
	es: ["¿Habilitar la entrada en la terminal remota?", "Los comandos escritos o pegados se ejecutarán en este host remoto como el usuario seleccionado. Una conexión, durante un máximo de 60 minutos. Habilítela solo si confía en este host.", "Cancelar", "Habilitar entrada"],
	fr: ["Autoriser la saisie dans le terminal distant ?", "Les commandes saisies ou collées seront exécutées sur cet hôte distant avec l’utilisateur sélectionné. Une connexion, 60 minutes au maximum. N’autorisez la saisie que si vous faites confiance à cet hôte.", "Annuler", "Autoriser la saisie"],
	de: ["Eingabe im Remote-Terminal zulassen?", "Eingegebene oder eingefügte Befehle werden auf diesem Remote-Host als ausgewählter Benutzer ausgeführt. Eine Verbindung, höchstens 60 Minuten. Nur bei einem vertrauenswürdigen Host zulassen.", "Abbrechen", "Eingabe zulassen"],
	"pt-BR": ["Habilitar entrada no terminal remoto?", "Os comandos digitados ou colados serão executados neste host remoto como o usuário selecionado. Uma conexão, por no máximo 60 minutos. Habilite somente se confiar neste host.", "Cancelar", "Habilitar entrada"],
};
export function shellInputWarning(locale: AppLocale, target: SshTarget): Electron.MessageBoxOptions {
	const [title, detail, cancel, enable] = messages[locale] ?? messages.en;
	return { type: "warning", title, message: `${target.user}@${target.host}:${target.port}`, detail, buttons: [cancel, enable], defaultId: 0, cancelId: 0, noLink: true };
}
