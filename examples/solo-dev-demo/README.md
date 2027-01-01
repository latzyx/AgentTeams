# 一人开发团队闭环演示

入口：Dashboard `http://127.0.0.1:13000/` → 「工作进展 → 工作台 → 一人团队」

设计与验收标准见 [docs/design/solo-dev-team.zh-CN.md](../../docs/design/solo-dev-team.zh-CN.md)。

## 一键演示

页面点击「一键运行演示闭环」，或调用：

```bash
curl -sS -X POST http://127.0.0.1:18001/api/v1/enterprise/solo-dev/demo \
  -H "Authorization: Bearer <管理员令牌>" -H "Content-Type: application/json" -d '{}'
```

演示会跑完：示例需求 1 → 拆解 → 开发 → 回归发现缺失项 → 自修 → 交付 → 沉淀 `solo-form-validation` 技能；
提交一条低分纠正反馈 → 经验回写 `SKILL.md`（版本递增）；示例需求 2（同类）→ 自动命中技能并复用。

## 通过 Dashboard 代理接口（同浏览器会话）

```bash
BASE=http://127.0.0.1:13000/api/agentteams/enterprise/solo-dev

# 从 IM 文本接入需求
curl -sS -X POST "$BASE/intake" -H "Content-Type: application/json" \
  -d '{"source":"im","from":"@lazy-zyx","text":"请为表单增加必填项校验\n缺少字段时展示错误提示"}'

# 从 Dashboard 提交需求
curl -sS -X POST "$BASE/requirements" -H "Content-Type: application/json" \
  -d '{"title":"给表单增加状态徽章","body":"展示保存结果状态","priority":"P1"}'

# 推进 / 跑完 / 反馈
curl -sS -X POST "$BASE/requirements/<id>/step" -H "Content-Type: application/json" -d '{}'
curl -sS -X POST "$BASE/requirements/<id>/run" -H "Content-Type: application/json" -d '{}'
curl -sS -X POST "$BASE/requirements/<id>/feedback" -H "Content-Type: application/json" \
  -d '{"rating":2,"comment":"修正：错误提示要定位到具体字段"}'

# 查看沉淀的技能、学习记录与维护中的示例工程
curl -sS "$BASE/skills"
curl -sS "$BASE/learning"
curl -sS "$BASE/workspace"

# 核对技能确实进入团队技能目录
curl -sS "http://127.0.0.1:18001/api/v1/skills?team=solo-dev-team"
```
