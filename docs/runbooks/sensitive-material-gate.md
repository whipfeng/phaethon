# 敏感物料门禁（CA / 证书 / roster / policy）

> 日期：2026-12-13
> 适用：公开仓库 `whipfeng/phaethon` 的全部提交端（本机、其他机器、网页、fork PR）

目标：CA 私钥、证书、roster/policy/registry、运维证书等物料**不得进入版本历史**。红线定义见
[`docs/specs/doc_management_spec.md`](../specs/doc_management_spec.md) §5.1。

## 1. 本地防线（仓库内已提供）

| 层 | 文件 | 作用 | 绕过方式 |
|---|---|---|---|
| 忽略 | `.gitignore` | 阻止 `git add .` 带入 `ca.*`、`*.crt/*.key/*.pem`、`roster/policy/registry/ops.json`、`/scripts/.ca/`、`/data/`、`/archive/` | `git add -f` |
| 提交 | `.githooks/pre-commit` | `sensitive-scan.py --staged`：暂存区路径 + 内容扫描，命中拒绝提交；无 Python 时 fail-closed | `git commit --no-verify` |
| 推送 | `.githooks/pre-push` | 对被推送的每个提交跑 `--commit <sha>`（路径 + 内容）；无 Python 时拒绝推送 | `git push --no-verify` |

每台开发机首次克隆后执行一次：

```bash
git config core.hooksPath .githooks
```

手动审计（脚本内部已强制 UTF-8，Windows 中文控制台可直接跑）：

```bash
python3 scripts/sensitive-scan.py --tree
python3 scripts/sensitive-scan.py --commit <sha>
```

> 注意：CLI/IDE 若注入了自己的 `core.hooksPath`，需要把敏感扫描合并进它的 hook，或改用等效门禁；
> 不得因为“已有 hook”就跳过本仓库的扫描。

## 2. 服务端硬门禁（GitHub，必须配置一次）

本地 hook 只防手滑，**防不住其他机器、网页端和 fork**。以下配置对所有客户端生效：

1. **Ruleset / Branch protection 针对 `master`**
   - Require a pull request before merging
   - Require status checks → 选择 `scan`（`.github/workflows/sensitive-scan.yml` 的 job）
   - Block force pushes
   - Bypass list 留空（经典保护勾选 Include administrators）
2. **Secret scanning + Push protection**（Settings → Code security）
   - 公开仓库免费；开启后私钥类（`BEGIN … PRIVATE KEY`、token）在任何分支的 push 都会被服务端拦截
   - 注意：公开证书 `ca.crt`、`roster.json` 不属于 secret 特征，**push protection 不会拦**
3. **保护门禁文件本身**
   - `.github/CODEOWNERS` 已把 `.github/workflows/`、`scripts/sensitive-scan.py`、`.githooks/` 分配给仓库所有者
   - 在 master 上开启 Require review from Code Owners，防止 PR 直接把扫描器或 workflow 改成 `exit 0`
   - 单人维护时 GitHub 不允许自批 PR：要么增加一名 reviewer，要么接受“改门禁文件必须人工复核”的残余风险

## 3. 能挡住什么 / 挡不住什么

| 场景 | 结果 |
|---|---|
| 任意客户端合入 `master` | 服务端 required check 拦截 |
| 任意客户端 push 私钥/token 到任意分支 | push protection 拦截 |
| 任意客户端 push `ca.crt`/`roster.json` 到**新分支** | **挡不住**（需要企业版 push ruleset 按路径/后缀拦截，或把仓库改私有/收紧写权限） |
| 修改 workflow/扫描器来绕过 | 默认可绕过；靠 CODEOWNERS + required review 兜底 |
| 已经进入历史的对象 | 门禁不追溯；只能轮换 + 历史重写/平台清理 |

## 4. 发现泄漏后的处置

1. 立即停止使用对应物料：CA 走轮换（新 CA 签发全量身份 + roster/policy 切换），旧 CA 永久不再信任。
2. 从当前树删除文件并提交；确认 `sensitive-scan.py --tree` 通过。
3. 评估是否已进入历史/已推送：按 §5.1 的历史事故流程重写，或联系 GitHub Support 清理不可达对象。
4. 通知所有持有旧克隆的协作者重新克隆；轮换后旧的 identity/证书包全部作废。
