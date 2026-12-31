// Public /join page: one link an invited teammate (or their coding agent) can open and follow
// end to end, with no sign-in. Short domain tokens (teuet, CLI, node, L0) stay canonical English.

export const messages = {
  "join.title": { en: "Join the team", zh: "加入团队" },
  "join.heading": { en: "Join the team", zh: "加入团队" },
  "join.guide": { en: "Joining guide", zh: "加入团队指南" },
  "join.intro": {
    en: "Everyone on the team shares one server. You get your own supervisor, and your own work runs on your own machine. Running items of teammates is optional and off. The first person to use this link joins under the invited name. Keep it private.",
    zh: "团队所有人共用一个服务器。你会有自己的主管，你自己的工作在你自己的机器上运行。运行队友的工作项是可选的，默认关闭。第一个使用此链接的人将以受邀者的名字加入团队。请妥善保管链接。",
  },
  "join.missingToken": {
    en: "The link needs both the member name and token after #. Ask your inviter for a fresh link from `teuet invite NAME`.",
    zh: "链接中 # 后需要包含成员名和令牌。请让邀请你的人用 `teuet invite NAME` 重新生成一个链接。",
  },
  // Shown under the missing-token banner so a link opened with no (or an expired) invite is never a
  // dead end (SPEC review): the command above renders, never with its backticks left in, and this
  // always gives somewhere else to go.
  "join.goHome": { en: "Go to the app", zh: "前往应用" },
  "join.platformLabel": { en: "Platform", zh: "平台" },
  "join.platform.macos": { en: "macOS", zh: "macOS" },
  "join.platform.linux": { en: "Linux", zh: "Linux" },
  // The Windows installation flow currently uses WSL.
  "join.platform.wsl": { en: "WSL (Windows)", zh: "WSL（Windows）" },
  "join.step.install": { en: "1. Install the CLI", zh: "1. 安装命令行工具" },
  "join.step.join": { en: "2. Join the team", zh: "2. 加入团队" },
  "join.pasteLink": {
    en: "In your team's checkout, paste the whole link at the hidden prompt. On a shared machine, run `teuet join` alone and paste the link at the hidden prompt. Look for “this machine is ready to work” or follow the next action.",
    zh: "在团队仓库中运行，并在隐藏输入提示处粘贴完整链接。使用共享机器时，只运行 `teuet join`，然后在隐藏输入提示处粘贴链接。等到程序提示此机器已就绪，或按提示完成下一步。",
  },
  "join.installFallback": {
    en: "Fallback: build from source with `go install github.com/teuet/teuet/cmd/teuet@latest`.",
    zh: "备用方案：使用 `go install github.com/teuet/teuet/cmd/teuet@latest` 从源码构建。",
  },
  "join.install.wsl": {
    en: "Run this inside a WSL terminal (not PowerShell or cmd.exe): the installer is a POSIX shell script.",
    zh: "请在 WSL 终端中运行（而非 PowerShell 或 cmd.exe）：安装脚本是 POSIX shell 脚本。",
  },
  "join.service.macos": {
    en: "Installs a background service with launchd.",
    zh: "通过 launchd 安装后台服务。",
  },
  "join.service.linux": {
    en: "Installs a background service with systemd --user.",
    zh: "通过 systemd --user 安装后台服务。",
  },
  "join.service.wsl": {
    en: "Installs a systemd --user unit inside WSL. If systemd is missing, set `systemd=true` under `[boot]` in /etc/wsl.conf, run `wsl --shutdown` and reopen WSL.",
    zh: "在 WSL 中安装 systemd --user 单元。若缺少 systemd，在 /etc/wsl.conf 的 `[boot]` 下设置 `systemd=true`，运行 `wsl --shutdown` 后重新打开 WSL。",
  },
  "join.copy": { en: "Copy", zh: "复制" },
  "join.copied": { en: "Copied", zh: "已复制" },
  "join.copyFailed": { en: "Copy failed; select the text and copy it manually.", zh: "复制失败，请手动选中并复制。" },
};
