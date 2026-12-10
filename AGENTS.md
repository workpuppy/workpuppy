# AGENTS.md

本仓库给 AI 协作者的工作约定。**每次任务收尾都按这里执行，不用再问。**

## 收尾 = 验证 + 提交 + 推送

1. **先验证**：`go vet ./...`、`go test ./...` 必须全绿（至少跑受影响的包）。
   改前端（`internal/webui/assets/`）还要出图核对：预览页 + headless Edge 截图，
   见下面的 `.theme-preview/` 约定。
2. **再提交**：只 `git add` 本次任务真正改过的文件，一个任务一个提交；
   跨主题的改动拆成多个提交。提交信息用中文 Conventional Commits：
   `feat(webui): 摘要` / `fix(scope): 摘要` / `chore(scope): 摘要`，
   正文用要点写清「改了什么 + 为什么 + 怎么验证的」。
3. **然后推送**：`git push origin main`（分支没有上游时用 `git push -u origin HEAD`）。
   推送失败要如实报告，不要假装成功。
4. 提交信息里不写"由 AI 生成"之类的话；不 amend/force-push 别人的提交。

**例外**：用户明确说"先别提交/先别推"时照办，并在收尾时说明改动还在工作区。

## `.theme-preview/`（本地草稿，已 gitignore）

前端改动的对比材料都放这里，不入库：

- `proto/`：预览页。要复用实装代码时，用脚本从 `app.js` 里**抽出真实函数**再渲染，
  避免"预览一份、实装一份"。
- `shots/`：headless Edge 截图（`--headless=new --screenshot=... --virtual-time-budget=4000`）。
- `commit-*.txt`：本次提交信息草稿，配合 `git commit -F` 使用。

### README 截图怎么更新

`docs/images/*.png` 是入库的界面截图，重拍流程（脚本都在 `.theme-preview/`，不入库）：

1. `make-fixture.js` 生成演示数据（4 个账号 + 14 天账本）到 `run/`，注意它会先删掉
   `data/*.bak`——账本有「备份更完整就覆盖主文件」的兜底，不删会拿到上一轮的数据。
2. `run/wp.exe -config config.json` 起真实服务（端口 7873，所有定时任务已关，不会打上游）。
3. `shoot.js` 用 CDP 驱动 headless Edge：写 localStorage 里的管理密码与主题 → 整页 reload → 截图。
   把结果覆盖到 `docs/images/` 即可。

演示数据里 **`cool_kind` 必须是数字**（`CoolKind` 是 int），写成字符串会让整份 `state.json` 反序列化失败，
表现为账号全部 credits=0。

## 代码风格

- 注释用中文，写「为什么」而不是复述代码；被推翻的旧方案在注释里留一句结论。
- 前端没有构建步骤：`internal/webui/assets/` 下的文件直接 `go:embed` 进二进制，
  改完必须重新编译/重启才生效。
