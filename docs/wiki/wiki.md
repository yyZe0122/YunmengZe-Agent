# Wiki 使用与维护

Wiki 使用仓库内固定版本的 Docsify 5.1.0 渲染 Markdown。

## 阅读与预览

双击 `docs/wiki/index.html` 可离线浏览目录、正文和全文搜索。
文件模式的全文搜索依赖浏览器本地存储（IndexedDB），若浏览器限制 `file://` 的本地存储导致搜索不可用，可用 `start-wiki.cmd` 或 `python scripts/serve_wiki.py` 启动后通过 <http://127.0.0.1:8765/> 浏览。

编辑时可双击仓库根目录的 `start-wiki.cmd`，或在仓库根目录运行以下命令。

```sh
python scripts/serve_wiki.py
```

默认地址为 <http://127.0.0.1:8765/>。服务仅监听 `127.0.0.1`，支持 `--port 8766` 更换端口、`--open` 打开默认浏览器，按 Ctrl+C 停止。

离线包只收录 `docs/wiki/` 的首页、侧栏、缺页提示和侧栏列出的主题。本地服务只提供这些页面及站点资产。源码和其他仓库文档的链接在文件模式下打开本地文件，在 HTTP 预览中指向 GitHub 的 `main` 分支。

## 文件职责

| 文件或目录 | 职责 |
| --- | --- |
| `docs/wiki/README.md` | 总目录和网页首页 |
| `docs/wiki/_sidebar.md` | 侧栏导航、搜索索引和离线收录清单 |
| `docs/wiki/_404.md` | 缺页提示 |
| `docs/wiki/index.html` | 网页入口和 Docsify 配置 |
| `docs/wiki/assets/` | 固定版 Docsify、许可、依赖记录和站点样式 |
| `docs/wiki/assets/offline-pages.js` | 生成的离线 Markdown 数据 |
| `scripts/build_wiki_offline.py` | 从 Wiki Markdown 生成离线包 |
| `scripts/serve_wiki.py` | 启动时更新离线包并提供本地预览 |
| `start-wiki.cmd` | Windows 启动入口 |

## 更新文档

1. 原位更新对应主题页。新增或移除页面时，同步总目录和侧栏。
2. 在仓库根目录运行 `python scripts/build_wiki_offline.py`，然后刷新离线入口。
3. 通过本地服务预览时，修改正文后刷新。新增或移除页面后重启服务。
