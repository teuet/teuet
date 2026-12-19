// Public /join page: one link an invited teammate (or their coding agent) can open and follow
// end to end, with no sign-in. Short domain tokens (teuet, CLI, node, L0) stay canonical English.

export const messages = {
  "join.title": { en: "Join the team", zh: "加入团队" },
  "join.heading": { en: "Join the team", zh: "加入团队" },
  "join.intro": {
    en: "This link was minted for you and works once. Pick your platform below, run the commands in order, or hand the last block to your coding agent.",
    zh: "此链接为你专属生成，且仅可使用一次。请在下面选择你的平台，按顺序执行命令，或把最后一块直接交给你的编码 agent。",
  },
  "join.missingToken": {
    en: "This page needs the invite token in the link's fragment (after #). Ask whoever invited you for a fresh link from `teuet token mint --invite`.",
    zh: "此页面需要链接片段（# 之后）中的邀请令牌。请让邀请你的人用 `teuet token mint --invite` 重新生成一个链接。",
  },
  // Shown under the missing-token banner so a link opened with no (or an expired) invite is never a
  // dead end (SPEC review): the command above renders, never with its backticks left in, and this
  // always gives somewhere else to go.
  "join.goHome": { en: "Go to the app", zh: "前往应用" },
  "join.platform.macos": { en: "macOS", zh: "macOS" },
  "join.platform.linux": { en: "Linux", zh: "Linux" },
  // Native Windows has no shell to run the installer in and no service manager `teuet` can use
  // (SPEC §8.3; internal/cli/node_service.go's windowsWSLInstruction): a Windows machine always
  // joins from inside WSL, so the tab says so rather than offering a "Windows" path that would
  // fail at the first command.
  "join.platform.wsl": { en: "WSL (Windows)", zh: "WSL（Windows）" },
  "join.step.install": { en: "1. Install the CLI", zh: "1. 安装命令行工具" },
  "join.step.join": { en: "2. Join the team", zh: "2. 加入团队" },
  "join.step.service": { en: "3. Run as a background service", zh: "3. 以后台服务方式运行" },
  "join.step.agent": { en: "Give this to your coding agent", zh: "交给你的编码 agent" },
  "join.installFallback": {
    en: "Fallback: build from source with `go install github.com/teuet/teuet/cmd/teuet@latest`.",
    zh: "备用方案：使用 `go install github.com/teuet/teuet/cmd/teuet@latest` 从源码构建。",
  },
  "join.install.wsl": {
    en: "Run this inside a WSL terminal (not PowerShell or cmd.exe): the installer is a POSIX shell script.",
    zh: "请在 WSL 终端中运行（而非 PowerShell 或 cmd.exe）：安装脚本是 POSIX shell 脚本。",
  },
  "join.service.macos": {
    en: "Installs a launchd LaunchAgent, so it keeps running after you close this terminal and across reboots.",
    zh: "将安装一个 launchd LaunchAgent，关闭此终端或重启后仍会继续运行。",
  },
  "join.service.linux": {
    en: "Installs a systemd --user unit, so it keeps running after you close this terminal and across reboots.",
    zh: "将安装一个 systemd --user 单元，关闭此终端或重启后仍会继续运行。",
  },
  "join.service.wsl": {
    en: "Installs a systemd --user unit inside WSL — first enable systemd there (`systemd=true` under `[boot]` in /etc/wsl.conf, then `wsl --shutdown` and reopen it) if `teuet node service install` reports systemd is missing. This step has no effect run from native Windows.",
    zh: "将在 WSL 内安装一个 systemd --user 单元——如果 `teuet node service install` 报告找不到 systemd，请先在 /etc/wsl.conf 的 [boot] 下设置 `systemd=true`，然后执行 `wsl --shutdown` 并重新打开。此步骤在原生 Windows 下无效。",
  },
  "join.copy": { en: "Copy", zh: "复制" },
  "join.copied": { en: "Copied", zh: "已复制" },
  "join.copyFailed": { en: "Copy failed; select the text and copy it manually.", zh: "复制失败，请手动选中并复制。" },
};
