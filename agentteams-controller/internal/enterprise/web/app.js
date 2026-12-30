"use strict";

const $ = (id) => document.getElementById(id);
const base = "/api/v1/enterprise";
const esc = (s) =>
  String(s ?? "").replace(
    /[&<>"']/g,
    (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c],
  );
const fmt = (value) => (value ? new Date(value).toLocaleString("zh-CN", { hour12: false }) : "—");
const paths = {
  org: "M10 3h4v4h-4zM12 7v4M5 15v-4h14v4M3 15h4v5H3zM17 15h4v5h-4z",
  endpoints: "M5 15l-2 6 6-2m-2-5L4 9l5-1c3-4 7-5 12-5 0 5-1 9-5 12l-1 5-5-3z M14 9l1 1",
  tools: "M9 5 4 12l5 7m6-14 5 7-5 7M13 4l-2 16",
  sessions: "M3 4h18v13H3zM8 21h8m-4-4v4M6 13h5",
  work: "M3 4h18v13H9l-6 4z M8 9h8m-8 4h4",
  folder: "M3 5h7l2 3h9v11H3z",
  add: "M12 5v14M5 12h14",
  sync: "M4 11a8 8 0 0 1 14-4l2 3m0-6v6h-6m6 3a8 8 0 0 1-14 4l-2-3m0 6v-6h6",
};
const icon = (key) => `<svg viewBox="0 0 24 24" aria-hidden="true"><path d="${paths[key]}"/></svg>`;
const pill = (label, tone = "") => `<span class="pill ${tone}">${esc(label)}</span>`;
const btn = (id, label, kind = "", symbol = "") =>
  `<button type="button" id="${id}" class="${kind}">${symbol ? icon(symbol) : ""}${esc(label)}</button>`;
const empty = (key, title, hint = "") =>
  `<div class="empty">${icon(key)}<h3>${esc(title)}</h3><p>${esc(hint)}</p></div>`;
const box = (html) => `<div class="panel">${html}</div>`;
const notice = (msg, tone = "") => `<div class="notice ${tone}">${esc(msg)}</div>`;
const table = (cols, rows) =>
  `<div class="table"><table><thead><tr>${cols.map((c) => `<th>${esc(c)}</th>`).join("")}</tr></thead><tbody>${rows.map((row) => `<tr>${row.map((c) => `<td>${c}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`;
const options = (rows, selected = "") =>
  rows
    .map(
      ([v, label]) =>
        `<option value="${esc(v)}" ${String(v) === String(selected) ? "selected" : ""}>${esc(label)}</option>`,
    )
    .join("");
const checks = (rows, values = []) =>
  `<div class="checks">${rows.map(([id, name]) => `<label class="check"><input type="checkbox" name="items" value="${esc(id)}" ${values.includes(id) ? "checked" : ""}>${esc(name)}</label>`).join("") || "<p>暂无可选项</p>"}</div>`;
const input = (key, label, attrs = "") => `<label>${esc(label)}<input name="${key}" ${attrs}></label>`;

let token = "",
  me,
  resources = {},
  org = {},
  endpoints = [],
  policies = [],
  selectedDept = 0,
  selectedEndpoint = "",
  page = "",
  pending,
  view = 0,
  toastTimer;
const tabs = {
  org: ["组织架构", "从企业微信同步部门和成员，按主部门配置访问权限。"],
  endpoints: ["发布管理", "在稳定的 Endpoint 下切换版本、管理访问范围和调用密钥。"],
  tools: ["MCP 工具授权", "为每个 Agent 单独选择允许发现和调用的工具。"],
  sessions: ["登录会话", "查看企业微信签发的浏览器会话和短期 API 令牌。"],
  work: ["我的服务", "选择获授权的 Agent 发起对话。"],
};

function toast(message, bad = false) {
  clearTimeout(toastTimer);
  $("toast").className = bad ? "problem" : "";
  $("toast").textContent = message;
  $("toast").hidden = false;
  toastTimer = setTimeout(() => ($("toast").hidden = true), 4500);
}

async function api(path, method = "GET", body) {
  const headers = { "X-AgentTeams-Console": "1" };
  if (token) headers.Authorization = "Bearer " + token;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const response = await fetch(base + path, {
    method,
    headers,
    body: JSON.stringify(body),
    cache: "no-store",
    redirect: "error",
    credentials: "same-origin",
    signal: AbortSignal.timeout(315000),
  });
  if (response.status === 204) return null;
  const data = await response.json().catch(() => null);
  if (!response.ok) {
    const error = new Error(data?.message || data?.error?.message || `请求失败（${response.status}）`);
    error.status = response.status;
    throw error;
  }
  if (data === null) throw new Error("服务响应不完整");
  return data;
}

function showError(e) {
  if (e.status === 401) {
    signedOut("登录已失效，请重新登录");
    return;
  }
  if ($("modal").open) $("form-error").textContent = e.message;
  else toast(e.message, true);
}

function on(id, task) {
  const el = $(id);
  if (!el) return;
  el.onclick = async (event) => {
    el.disabled = true;
    try {
      await task(event);
    } catch (e) {
      showError(e);
    } finally {
      el.disabled = false;
    }
  };
}

function showDialog(title, fields, submitLabel, task, wide = false) {
  $("modal-title").textContent = title;
  $("modal").className = wide ? "wide" : "";
  $("fields").innerHTML = fields;
  $("fields").scrollTop = 0;
  $("form-error").textContent = "";
  $("cancel").textContent = task ? "取消" : "关闭";
  $("submit").hidden = !task;
  $("submit").textContent = submitLabel || "确认";
  $("submit").disabled = false;
  pending = task;
  if (!$("modal").open) $("modal").showModal();
}

$("modal-form").onsubmit = async (e) => {
  e.preventDefault();
  if (!pending || $("submit").disabled) return;
  const task = pending;
  $("submit").disabled = true;
  $("form-error").textContent = "";
  try {
    const close = await task(new FormData(e.target));
    if (pending === task && close !== false) $("modal").close();
  } catch (err) {
    if (pending === task && $("modal").open) showError(err);
  } finally {
    if (pending === task) $("submit").disabled = false;
  }
};
$("close").onclick = $("cancel").onclick = () => $("modal").close();
$("modal").onclose = () => {
  if ($("modal").open) return;
  pending = undefined;
  $("fields").replaceChildren();
};

function reveal(label, secret, tip) {
  showDialog(
    label,
    notice(tip, "warn") +
      `<label>本次凭据<input readonly id="secret" value="${esc(secret)}" autocomplete="off"></label>${btn("copy", "复制凭据")}`,
  );
  on("copy", async () => {
    await navigator.clipboard.writeText(secret);
    $("copy").textContent = "已复制";
  });
}

function signedOut(error = "") {
  view++;
  token = "";
  me = null;
  org = {};
  endpoints = [];
  policies = [];
  resources = {};
  page = "";
  selectedDept = 0;
  selectedEndpoint = "";
  if ($("modal").open) $("modal").close();
  $("content").replaceChildren();
  $("shell").hidden = true;
  $("login").hidden = false;
  $("login-error").textContent = error;
}

async function start() {
  me = await api("/me");
  $("login").hidden = true;
  $("shell").hidden = false;
  $("user").textContent = me.displayName || me.name;
  $("initial").textContent = (me.displayName || me.name).slice(0, 1).toUpperCase();
  $("role").textContent = me.admin ? "管理员" : "企业成员";
  const routes = me.admin ? ["org", "endpoints", "tools", "sessions", "work"] : ["work"];
  $("nav").innerHTML = routes.map((id) => btn("tab-" + id, tabs[id][0], "", id)).join("");
  for (const id of routes) on("tab-" + id, () => load(id));
  await load(routes[0]);
}

$("login-form").onsubmit = async (e) => {
  e.preventDefault();
  token = new FormData(e.target)
    .get("token")
    .trim()
    .replace(/^Bearer\s+/i, "");
  e.target.reset();
  try {
    await start();
  } catch (e) {
    signedOut(e.message);
  }
};
on("exit", async () => {
  if (!token || token.startsWith("ates_")) await api("/logout", "POST");
  signedOut();
});
on("refresh", () => load(page));

async function load(id) {
  const seq = ++view;
  page = id;
  $("section").textContent = $("title").textContent = tabs[id][0];
  $("subtitle").textContent = tabs[id][1];
  $("actions").replaceChildren();
  document
    .querySelectorAll("nav button")
    .forEach((el) => el.classList.toggle("active", el.id === "tab-" + id));
  $("content").innerHTML = box(empty("sync", "正在获取数据…"));
  try {
    const info = me.admin ? await api("/resources") : {};
    if (seq !== view) return;
    resources = info;
    if (id === "org" && !info.wecom) {
      $("content").innerHTML = box(
        empty("org", "企业微信尚未配置", "请为 Controller 设置 CorpID、AgentID 和应用 Secret，然后重启。"),
      );
      return;
    }
    const [directory, items] = await Promise.all([
      info.wecom && ["org", "endpoints"].includes(id) ? api("/organization") : null,
      id === "tools"
        ? api("/mcp")
        : id === "sessions"
          ? api("/sessions")
          : id === "org"
            ? null
            : api("/endpoints"),
    ]);
    if (seq !== view) return;
    org = directory || {};
    if (org.incomplete) org.rules = org.pendingRules || [];
    org.departments ??= [];
    org.rules ??= [];
    org.members ??= [];
    if (id === "org") renderOrg();
    if (id === "endpoints") {
      endpoints = items;
      renderEndpoints();
    }
    if (id === "tools") {
      policies = items;
      renderPolicies();
    }
    if (id === "sessions") renderSessions(items);
    if (id === "work") renderWork(items.filter((e) => e.enabled));
  } catch (e) {
    if (seq !== view) return;
    if (e.status === 401) signedOut("请重新登录");
    else $("content").innerHTML = notice(e.message, "danger");
  }
}

const deptName = (id, depts = org.departments) => depts?.find((d) => d.id === id)?.name || `部门 #${id}`;
function departmentOptions(departments = org.departments) {
  const children = new Map();
  for (const d of departments) {
    if (!children.has(d.parentId)) children.set(d.parentId, []);
    children.get(d.parentId).push(d);
  }
  const result = [];
  function visit(parent, prefix) {
    for (const d of (children.get(parent) || []).sort((a, b) => b.order - a.order || a.id - b.id)) {
      result.push([d.id, prefix + d.name]);
      visit(d.id, prefix + d.name + " / ");
    }
  }
  visit(0, "");
  return result;
}
function grantText(m) {
  if (!m) return "—";
  if (m.permissionLevel === 1) return "系统管理员";
  if (m.teams?.length) return "团队 · " + m.teams.join("、");
  if (m.workers?.length) return "Agent · " + m.workers.join("、");
  return "未授权";
}

function renderOrg() {
  const members = org.members,
    active = members.filter((m) => m.active);
  const counts = new Map(),
    children = new Map();
  for (const m of active) counts.set(m.departmentId, (counts.get(m.departmentId) || 0) + 1);
  for (const d of org.departments) {
    if (!children.has(d.parentId)) children.set(d.parentId, []);
    children.get(d.parentId).push(d);
  }
  if (!org.departments.some((d) => d.id === selectedDept)) selectedDept = 0;
  $("actions").innerHTML = btn("edit-grants", "部门授权") + btn("sync", "预览同步", "primary", "sync");
  $("edit-grants").disabled = !org.departments.length;
  on("sync", () => preview(null));
  on("edit-grants", editGrants);
  const tree = (id) =>
    (children.get(id) || [])
      .sort((a, b) => b.order - a.order || a.id - b.id)
      .map(
        (d) =>
          `<li><button data-dept="${d.id}" title="${esc(d.name)}">${icon("folder")}<span>${esc(d.name)}</span><small>${counts.get(d.id) || 0}</small></button><ul>${tree(d.id)}</ul></li>`,
      )
      .join("");
  const warning = org.incomplete
    ? "上次同步尚未完成，部门授权显示待应用的规则。请重新预览并核对成员。"
    : org.syncNotice;
  $("content").innerHTML =
    (warning ? notice(warning, "warn") : "") +
    `<div class="split">
    <div class="tree"><h3>组织树</h3><input id="dept-search" type="search" placeholder="搜索部门" aria-label="搜索部门">
    <button data-dept="0">${icon("org")}<span>全部成员</span><small>${active.length}</small></button><ul id="branches">${tree(0)}</ul>
    <p id="no-dept" hidden>没有匹配的部门</p></div>
    <div><div class="toolbar"><h2 id="dept-name"></h2><input id="search" type="search" placeholder="搜索姓名、账号或职位" aria-label="搜索成员"></div>
    <div class="spread strip"><span id="scope"></span><label class="check"><input id="descendants" type="checkbox">包含下级部门</label></div>
    <div id="people"></div><div class="spread strip"><span id="total"></span><div class="actions">${btn("prev", "上一页")}${btn("next", "下一页")}</div></div></div>
    </div><div class="spread"><p>企业微信 · 上次同步 ${esc(fmt(org.syncedAt))} · ${resources.syncIntervalSeconds ? "每 " + Math.round(resources.syncIntervalSeconds / 60) + " 分钟同步" : "手动同步"}</p><p>${org.departments.length} 个部门 · ${active.length} 人在职 · ${members.length - active.length} 人已停用</p></div>`;
  let offset = 0;
  const render = () => {
    document
      .querySelectorAll("[data-dept]")
      .forEach((b) => b.classList.toggle("active", Number(b.dataset.dept) === selectedDept));
    $("dept-name").textContent = selectedDept ? deptName(selectedDept) : "全部成员";
    $("descendants").disabled = !selectedDept;
    const scope = new Set([selectedDept]);
    if ($("descendants").checked)
      for (const id of scope) for (const d of children.get(id) || []) scope.add(d.id);
    const q = $("search").value.trim().toLowerCase();
    const rows = members.filter(
      (m) =>
        (!selectedDept || scope.has(m.departmentId)) &&
        [m.name, m.userId, m.position, m.human].some((t) => t?.toLowerCase().includes(q)),
    );
    const rule = org.rules.find((r) => r.departmentId === selectedDept);
    $("scope").textContent = selectedDept ? "本部门权限 · " + grantText(rule) : "单主部门制 · 仅按主部门授权";
    const current = rows.slice(offset, offset + 20);
    $("people").innerHTML = rows.length
      ? table(
          ["姓名 / 账号", "主部门", "职位", "访问范围", "状态"],
          current.map((m, i) => [
            `${btn("member-" + i, m.name, "member")} ${m.leader ? pill("负责人", "good") : ""}<small>${esc(m.userId)}</small>`,
            esc(deptName(m.departmentId)),
            esc(m.position || "—"),
            esc(grantText(m)),
            !m.active
              ? pill("已停用", "bad")
              : m.phase === "Active"
                ? pill("在职", "good")
                : pill(m.phase === "Failed" ? "开通失败" : "开通中", "amber"),
          ]),
        )
      : empty(
          "org",
          members.length ? "没有匹配的成员" : "尚未导入通讯录",
          members.length ? "可切换部门或调整关键词。" : "点击右上角的「预览同步」，先核对部门和人员变化。",
        );
    current.forEach((m, i) =>
      on("member-" + i, () => {
        const path =
          departmentOptions().find(([id]) => id === m.departmentId)?.[1] || deptName(m.departmentId);
        showDialog(
          m.name,
          notice(path) +
            table(
              ["成员信息", "详情"],
              [
                ["企业微信账号", esc(m.userId)],
                ["职位", esc(m.position || "—")],
                ["主部门负责人", m.leader ? "是" : "否"],
                [
                  "账号状态",
                  !m.active ? "已停用" : m.phase === "Active" ? "已开通" : esc(m.phase || "开通中"),
                ],
                ["权限级别", "L" + esc(m.permissionLevel)],
                ["访问范围", esc(grantText(m))],
              ],
            ) +
            `<label>Human 资源名<input readonly value="${esc(m.human)}"></label>`,
        );
      }),
    );
    $("total").textContent = `共 ${rows.length} 人 · 第 ${Math.floor(offset / 20) + 1} 页`;
    $("prev").disabled = offset === 0;
    $("next").disabled = offset + 20 >= rows.length;
  };
  document.querySelectorAll("[data-dept]").forEach(
    (b) =>
      (b.onclick = () => {
        selectedDept = Number(b.dataset.dept);
        offset = 0;
        render();
      }),
  );
  $("dept-search").oninput = () => {
    const q = $("dept-search").value.trim().toLowerCase();
    const branches = Array.from($("branches").querySelectorAll("li")).reverse();
    let matches = 0;
    for (const li of branches) {
      const match = li.firstElementChild.title.toLowerCase().includes(q);
      li.hidden = !match && !li.lastElementChild.querySelector(":scope > li:not([hidden])");
      if (match) matches++;
    }
    $("no-dept").hidden = !q || matches > 0;
  };
  $("search").oninput = $("descendants").onchange = () => {
    offset = 0;
    render();
  };
  $("prev").onclick = () => {
    offset -= 20;
    render();
  };
  $("next").onclick = () => {
    offset += 20;
    render();
  };
  render();
}

function editGrants() {
  showDialog(
    "部门授权",
    `<label>主部门<select name="department" id="grant-dept">${options(departmentOptions(), selectedDept)}</select></label>
    <label>访问范围<select name="kind" id="grant-type"><option value="">不授予团队或 Agent</option><option value="teams">指定团队</option><option value="workers">指定 Agent</option></select></label>
    <div id="choices"></div>${notice("只影响本部门成员，不向下级部门继承。保存前会重新预览企微通讯录和权限变化。")}`,
    "预览变更",
    async (form) => {
      const departmentId = Number(form.get("department")),
        type = form.get("kind"),
        items = form.getAll("items");
      if (type && !items.length) throw new Error("请至少选择一项资源");
      const rules = org.rules.filter((r) => r.departmentId !== departmentId);
      if (type) rules.push({ departmentId, [type]: items });
      await preview(rules);
    },
  );
  const render = (reset) => {
    const rule = org.rules.find((r) => r.departmentId === Number($("grant-dept").value));
    if (reset) $("grant-type").value = rule?.teams?.length ? "teams" : rule?.workers?.length ? "workers" : "";
    const type = $("grant-type").value;
    const names = type === "teams" ? resources.teams : resources.workers.map((w) => w.name);
    $("choices").innerHTML = type
      ? checks(
          names.map((n) => [n, n]),
          rule?.[type],
        )
      : "";
  };
  $("grant-dept").onchange = () => render(true);
  $("grant-type").onchange = () => render(false);
  render(true);
}

async function preview(rules) {
  const p = await api("/organization/preview", "POST", { rules });
  const names = {
    create: "新增",
    transfer: "调岗",
    update: "更新",
    suspend: "停用",
    restore: "恢复",
    missing: "不再可见",
  };
  const removed = p.removed.map((d) => d.name);
  const targetIDs = new Set(p.departments.map((d) => d.id));
  const orphaned = (p.rules || []).filter((r) => !targetIDs.has(r.departmentId));
  const changes = p.changes.map(({ action, before, after }) => [
    pill(names[action], action === "suspend" || action === "missing" ? "bad" : "good"),
    `<strong>${esc(after.name)}</strong><small>${esc(after.userId)}</small>`,
    before ? `${esc(deptName(before.departmentId))}<small>${esc(grantText(before))}</small>` : "—",
    after.active
      ? `${esc(deptName(after.departmentId, p.departments))}<small>${esc(grantText(after))}</small>`
      : "已停用",
  ]);
  const oldIDs = new Map(org.departments.map((d) => [d.id, d]));
  const deptDiff = p.departments.filter((d) => {
    const old = oldIDs.get(d.id);
    return !old || old.parentId !== d.parentId || old.name !== d.name;
  });
  const warnings =
    p.issues.map((i) => notice(i, "danger")).join("") +
    (orphaned.length ? btn("drop-rules", "移除已消失部门的授权后重新预览") : "") +
    (removed.length ? notice("将移除部门 " + removed.join("、"), "warn") : "");
  const text = `${p.departments.length} 个部门 · ${p.total} 人在职 · ${changes.length} 条人员变更`;
  showDialog(
    "同步预览",
    notice(text) +
      warnings +
      (deptDiff.length
        ? `<details><summary>查看新增或调整的 ${deptDiff.length} 个部门</summary>${table(
            ["部门", "上级部门"],
            deptDiff.map((d) => [
              esc(d.name),
              esc(d.parentId ? deptName(d.parentId, p.departments) : "根部门"),
            ]),
          )}</details>`
        : "") +
      (changes.length ? table(["变更", "成员", "调整前", "调整后"], changes) : "<p>没有人员变更。</p>") +
      (p.needsConfirmation
        ? `<label class="check"><input required name="confirm" type="checkbox">我已核对可见范围，确认停用离职或不再可见的账号，并应用部门移除。</label>`
        : ""),
    "确认同步",
    p.issues.length
      ? null
      : async (form) => {
          await api("/organization/sync", "POST", {
            rules,
            revision: p.revision,
            confirmOffboarding: form.has("confirm"),
          });
          await load("org");
          toast(`同步完成，已处理 ${changes.length} 条人员变更`);
        },
    true,
  );
  on("drop-rules", () => preview(p.rules.filter((r) => targetIDs.has(r.departmentId))));
}

function endpointURL(name) {
  return location.origin + base + "/endpoints/" + encodeURIComponent(name) + "/v1/chat/completions";
}

async function change(e, action, extra = {}) {
  const result = await api("/endpoints/" + encodeURIComponent(e.name), "POST", {
    action,
    revision: e.revision || "",
    ...extra,
  });
  selectedEndpoint = e.name;
  await load("endpoints");
  return result;
}

function stage(e) {
  const targets = Object.entries(resources.targets)
    .filter(([, kind]) => kind === "remote" || kind === "managed")
    .map(([n, kind]) => ["target/" + n, (kind === "managed" ? "托管镜像" : "远程") + " · " + n]);
  for (const worker of resources.workers)
    if (worker.published) targets.push(["worker/" + worker.name, "Worker · " + worker.name]);
  if (!targets.length) {
    showDialog(
      "尚无可发布目标",
      notice(
        "请先为运行中的 Worker 开启 API 发布并保存调用密钥，或通过部署配置登记远程 Agent 或托管镜像。",
        "warn",
      ),
    );
    return;
  }
  showDialog(
    e ? "创建新版本" : "新建 Endpoint",
    (e
      ? notice("Endpoint · " + e.name)
      : input(
          "name",
          "Endpoint 名称",
          'required maxlength="48" pattern="[a-z][a-z0-9\\-]*" placeholder="例如 support"',
        )) +
      input("version", "版本号", 'required maxlength="64" placeholder="例如 v1.0.0"') +
      `<label>部署目标<select name="destination" id="destination">${options(targets)}</select></label><div id="worker-key"></div>` +
      input("note", "发布说明", 'maxlength="500" placeholder="可选，请勿填写凭据"') +
      "<p>新版本先保存为候选版本。点击发布并通过健康检查后才会接收流量。</p>",
    "创建版本",
    async (form) => {
      const [kind, value] = form.get("destination").split("/");
      await change(e || { name: form.get("name") }, "stage", {
        [kind]: value,
        version: form.get("version"),
        note: form.get("note"),
        workerKey: form.get("workerKey") || "",
      });
      toast("版本已创建");
    },
  );
  const update = () =>
    ($("worker-key").innerHTML = $("destination").value.startsWith("worker/")
      ? input(
          "workerKey",
          "Worker API 调用密钥",
          'required type="password" autocomplete="off" placeholder="atw_…"',
        )
      : "");
  $("destination").onchange = update;
  update();
}

function renderEndpoints() {
  $("actions").innerHTML = btn("new", "新建 Endpoint", "primary", "add");
  on("new", () => stage(null));
  const e = endpoints.find((e) => e.name === selectedEndpoint) || endpoints[0];
  if (!e) {
    $("content").innerHTML = box(
      empty("endpoints", "还没有 Endpoint", "选择 Worker、远程 Agent 或托管镜像，创建第一个版本。"),
    );
    return;
  }
  selectedEndpoint = e.name;
  const menu = endpoints
    .map(
      (entry, i) =>
        `<button id="endpoint-${i}" class="${e === entry ? "active" : ""}"><span>${esc(entry.name)}</span>${pill(entry.enabled ? "在线" : "未上线", entry.enabled ? "good" : "")}</button>`,
    )
    .join("");
  const versions = e.versions.slice().reverse();
  const keys = e.keys || [];
  $("content").innerHTML =
    `<div class="split"><div class="tree"><h3>Endpoint · ${endpoints.length}</h3>${menu}</div><div class="stack padded">
    <div class="spread"><h2>${esc(e.name)} ${pill(e.enabled ? "已发布" : e.active ? "已下线" : "待发布", e.enabled ? "good" : "")}</h2>
    <div class="actions">${btn("stage", "新版本", "", "add")}${e.previous ? btn("rollback", "回滚至 " + e.previous) : ""}${e.enabled ? btn("disable", "下线", "danger") : ""}</div></div>
    <pre>${esc(endpointURL(e.name))}</pre>
    <div class="spread"><p>并发上限 ${e.maxConcurrent} · ${e.departments?.length ? esc(e.departments.map((id) => deptName(id)).join("、")) : "仅管理员及调用密钥"}</p>${btn("access", "访问设置", "link")}</div>
    <h3>版本记录</h3>${table(
      ["版本", "部署目标", "创建时间", "操作"],
      versions.map((v, i) => [
        `<strong>${esc(v.version)}</strong> ${v.version === e.active && e.enabled ? pill("生产", "good") : ""}<small>${esc(v.note)}</small>`,
        esc(v.worker || v.target) +
          (v.image
            ? `<small title="${esc(v.image)}">镜像 · ${esc(v.image.split("@sha256:").pop().slice(0, 12))}</small>`
            : ""),
        esc(fmt(v.createdAt)),
        `<div class="row">${v.version === e.active && e.enabled ? "" : btn("publish-" + i, "发布", "link")}${v.worker ? btn("rotate-" + i, "更换凭据", "link") : ""}</div>`,
      ]),
    )}
    <div class="spread"><h3>调用密钥</h3>${btn("create-key", "签发密钥", "", "add")}</div>
    ${
      keys.length
        ? table(
            ["用途", "编号", "到期时间", "操作"],
            keys.map((k, i) => [
              esc(k.label),
              `<code>${esc(k.id)}</code>`,
              esc(fmt(k.expires)),
              btn("revoke-" + i, "吊销", "danger"),
            ]),
          )
        : "<p>未签发调用密钥。企业成员可以通过已授权的主部门访问。</p>"
    }
    </div></div>`;
  endpoints.forEach((entry, i) =>
    on("endpoint-" + i, () => {
      selectedEndpoint = entry.name;
      renderEndpoints();
    }),
  );
  on("stage", () => stage(e));
  on("disable", () =>
    showDialog(
      "下线 " + e.name,
      notice("下线会阻止后续调用。已签发密钥仍保留，重新发布后可继续使用。", "warn"),
      "确认下线",
      () => change(e, "disable"),
    ),
  );
  on("rollback", () =>
    showDialog("回滚 " + e.name, notice("将检查目标并把生产流量切换到 " + e.previous), "确认回滚", () =>
      change(e, "rollback"),
    ),
  );
  versions.forEach((v, i) => {
    on("publish-" + i, () =>
      showDialog(
        "发布 " + v.version,
        notice("健康检查通过后，" + e.name + " 的全部新请求将切换到此版本。"),
        "确认发布",
        () => change(e, "publish", { version: v.version }),
      ),
    );
    on("rotate-" + i, () =>
      showDialog(
        "更换 Worker 凭据",
        input("key", "新的 Worker 密钥", 'required type="password" autocomplete="off"'),
        "验证并保存",
        (f) => change(e, "worker-key", { version: v.version, workerKey: f.get("key") }),
      ),
    );
  });
  on("access", () =>
    showDialog(
      "访问设置",
      input(
        "limit",
        "每个 Controller 实例的并发上限",
        `type="number" min="1" max="256" required value="${e.maxConcurrent}"`,
      ) +
        "<h3>允许直接调用的主部门</h3>" +
        checks(departmentOptions(), e.departments || []) +
        notice("不包含下级部门。留空时仅管理员及持有调用密钥的系统可以访问。"),
      "保存",
      (f) =>
        change(e, "access", {
          maxConcurrent: Number(f.get("limit")),
          departments: f.getAll("items").map(Number),
        }),
    ),
  );
  on("create-key", () =>
    showDialog(
      "签发调用密钥",
      input("label", "用途", 'required maxlength="100" placeholder="例如 工单系统"') +
        input("days", "有效天数", 'type="number" required min="1" max="365" value="30"'),
      "签发",
      async (f) => {
        const result = await change(e, "key-create", {
          label: f.get("label"),
          expiresInDays: Number(f.get("days")),
        });
        reveal("密钥已签发", result.apiKey, "请立即保存到调用方的密钥管理系统。关闭后不可再次查看。");
      },
    ),
  );
  keys.forEach((key, i) =>
    on("revoke-" + i, () =>
      showDialog(
        "吊销密钥",
        notice("吊销后使用「" + key.label + "」的客户端将无法访问此 Endpoint。", "warn"),
        "确认吊销",
        () => change(e, "key-revoke", { keyId: key.id }),
      ),
    ),
  );
}

function renderPolicies() {
  $("actions").innerHTML = btn("new-rule", "新建授权", "primary", "add");
  on("new-rule", () => editPolicy());
  $("content").innerHTML = box(
    !policies.length
      ? empty("tools", "尚未授权任何工具", "选择已登记的 MCP 服务和 Agent，按需开放工具。")
      : table(
          ["MCP 服务", "Agent", "允许的工具", "操作"],
          policies.map((p, i) => [
            esc(p.server),
            esc(p.worker),
            p.tools.map((n) => pill(n, "good")).join(" ") || pill("已撤销"),
            `<div class="actions">${btn("edit-" + i, "调整", "link")}${p.tools.length ? btn("remove-" + i, "撤销", "danger") : ""}</div>`,
          ]),
        ),
  );
  policies.forEach((p, i) => {
    on("edit-" + i, () => editPolicy(p));
    on("remove-" + i, () =>
      showDialog(
        "撤销授权",
        notice("将撤销 " + p.worker + " 对 " + p.server + " 的全部工具访问权限。", "warn"),
        "确认撤销",
        () => savePolicy(p.server, p.worker, []),
      ),
    );
  });
}
async function savePolicy(server, worker, tools) {
  const old = policies.find((p) => p.server === server && p.worker === worker);
  await api("/mcp/" + encodeURIComponent(server) + "/" + encodeURIComponent(worker), "PUT", {
    revision: old?.revision || "",
    tools,
  });
  await load("tools");
  toast("工具权限已更新");
}
function editPolicy(p) {
  const servers = Object.entries(resources.targets)
    .filter(([, kind]) => kind === "mcp")
    .map(([n]) => [n, n]);
  if (!servers.length || !resources.workers.length) {
    showDialog("配置授权", notice("请先在部署配置中登记 MCP 服务并创建 Worker。", "warn"));
    return;
  }
  showDialog(
    "MCP 工具授权",
    `<label>MCP 服务<select name="server" id="server">${options(servers, p?.server)}</select></label>
    <label>Agent<select name="worker" id="worker">${options(
      resources.workers.map((w) => [w.name, w.name]),
      p?.worker,
    )}</select></label>
    <h3>允许调用的工具</h3><div id="tools"></div>` +
      notice("工具列表和实际调用都将限制为勾选的项目。原有审批仍由 Agent 执行。"),
    "保存授权",
    (form) => {
      const tools = form.getAll("items");
      if (!tools.length) throw new Error("请至少选择一个工具。撤销全部授权请使用列表中的「撤销」。");
      return savePolicy(form.get("server"), form.get("worker"), tools);
    },
  );
  let request = 0;
  const render = async () => {
    const seq = ++request,
      server = $("server").value,
      worker = $("worker").value,
      area = $("tools");
    area.textContent = "正在读取工具…";
    $("form-error").textContent = "";
    try {
      const tools = await api("/mcp/" + encodeURIComponent(server) + "/tools");
      if (seq !== request || !area.isConnected) return;
      const current = policies.find((rule) => rule.server === server && rule.worker === worker);
      area.innerHTML = checks(
        tools.map((n) => [n, n]),
        current?.tools,
      );
    } catch (e) {
      if (seq === request && area.isConnected) area.textContent = e.message;
    }
  };
  $("server").onchange = $("worker").onchange = render;
  return render();
}

function renderSessions(items) {
  $("content").innerHTML = box(
    items.length
      ? table(
          ["成员", "会话类型", "登录时间", "到期时间", "操作"],
          items.map((item, i) => [
            `<strong>${esc(item.displayName)}</strong><small>${esc(item.userId)}</small>`,
            pill(item.kind === "browser" ? "企业微信网页登录" : "API 令牌"),
            esc(fmt(item.issued)),
            esc(fmt(item.expires)),
            btn("end-" + i, "强制退出", "danger"),
          ]),
        )
      : empty("sessions", "暂无有效会话"),
  );
  items.forEach((item, i) =>
    on("end-" + i, () =>
      showDialog(
        "强制退出",
        notice(
          "确认结束 " +
            item.displayName +
            "（" +
            item.userId +
            "）的本次会话？" +
            (item.kind === "browser" ? "该会话签发的 API 令牌也会立即失效。" : ""),
          "warn",
        ),
        "确认退出",
        async () => {
          await api("/sessions/" + encodeURIComponent(item.id), "DELETE");
          await load("sessions");
        },
      ),
    ),
  );
}

function renderWork(items) {
  if (me.wecom && !token) {
    $("actions").innerHTML = btn("api-token", "获取临时 API 令牌");
    on("api-token", async () => {
      const result = await api("/session/token", "POST");
      reveal(
        "Controller API 令牌",
        result.token,
        "有效期至 " + fmt(result.expires) + "。退出登录后立即失效，请勿发送给他人。",
      );
    });
  }
  $("content").innerHTML = box(
    items.length
      ? table(
          ["服务名称", "生产版本", "调用地址", "操作"],
          items.map((e, i) => [
            `<strong>${esc(e.name)}</strong>`,
            pill(e.active, "good"),
            `<code>${esc(endpointURL(e.name))}</code>`,
            btn("chat-" + i, "发起对话", "link"),
          ]),
        )
      : empty("work", "暂时没有可用服务", "请联系管理员确认主部门和 Endpoint 访问权限。"),
  );
  items.forEach((e, i) =>
    on("chat-" + i, () => {
      const messages = [];
      showDialog(
        e.name + " · " + e.active,
        `<div id="history" class="stack"></div><label>发送给 Agent<textarea name="prompt" id="prompt" required maxlength="20000" placeholder="输入你的问题…"></textarea></label>`,
        "发送",
        async (form) => {
          const history = $("history"),
            content = form.get("prompt").trim();
          if (!content) throw new Error("请输入问题");
          const question = { role: "user", content };
          const result = await api(
            "/endpoints/" + encodeURIComponent(e.name) + "/v1/chat/completions",
            "POST",
            { model: e.name, messages: [...messages.slice(-62), question] },
          );
          const answer = result.choices?.[0]?.message?.content;
          if (typeof answer !== "string") throw new Error("目标未返回文本");
          if (!history.isConnected || !$("modal").open) return;
          messages.push(question, { role: "assistant", content: answer });
          $("history").insertAdjacentHTML(
            "beforeend",
            `<div>${notice(content)}</div><pre>${esc(answer)}</pre>`,
          );
          $("prompt").value = "";
          $("prompt").focus();
          $("fields").scrollTop = $("fields").scrollHeight;
          return false;
        },
        true,
      );
    }),
  );
}

(async () => {
  try {
    const options = await api("/options");
    $("wecom-login").hidden = !options.wecom;
    $("admin-login").open = !options.wecom;
    if (!options.wecom) {
      document.querySelector(".login-panel>p").textContent = "使用已授权的 Controller 令牌访问发布管理。";
    }
    await start();
  } catch (e) {
    signedOut(e.status === 401 ? "" : e.message);
  }
})();
