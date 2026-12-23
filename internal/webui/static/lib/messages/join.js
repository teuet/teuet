// Public /join page: one link an invited teammate (or their coding agent) can open and follow
// end to end, with no sign-in. Short domain tokens (teuet, CLI, node, L0) stay canonical English.

export const messages = {
  "join.title": { en: "Join the team", zh: "加入团队" },
  "join.heading": { en: "Join the team", zh: "加入团队" },
  "join.intro": {
    en: "This link was minted for you and works once. Pick your platform and run the commands below.",
    zh: "此链接为你专属生成，且仅可使用一次。请在下面选择你的平台并执行命令。",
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
  "join.pasteLink": {
    en: "In your team's checkout, run this and paste the whole link at the hidden prompt. Wait until this machine is ready.",
    zh: "在团队仓库中运行，并在隐藏输入提示处粘贴完整链接。等待此机器就绪。",
  },
  "join.legacyLink": {
    en: "Save the text after # in a private file named invite.token. Ask your inviter for your member ID.",
    zh: "将 # 后的内容存入私有文件 invite.token，向邀请人索取成员 ID。",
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
