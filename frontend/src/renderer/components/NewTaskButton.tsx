import { Plus } from "lucide-react";
import { useTranslation } from "react-i18next";
import { TopbarButton } from "./TopbarButton";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";

/** Same task action on the ordinary AO topbar and the authorized SSH project. */
export function NewTaskButton({ disabled, onClick, style }: { disabled?: boolean; onClick: () => void; style?: React.CSSProperties }) {
	const { t } = useTranslation();
	return <Tooltip>
		<TooltipTrigger asChild>
			<span className="inline-flex" style={style}>
				<TopbarButton aria-label={t("shell.newTask")} className="topbar-control--labeled" data-priority="primary"
					disabled={disabled} onClick={onClick} variant="accent">
					<Plus className="size-icon-md" aria-hidden="true" />
					<span data-compact-label>{t("newTask.task")}</span>
				</TopbarButton>
			</span>
		</TooltipTrigger>
		<TooltipContent side="bottom">{t("shell.newTask")}</TooltipContent>
	</Tooltip>;
}
