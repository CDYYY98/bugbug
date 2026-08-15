const state = {
  tab: "request",
  accounts: [],
  parents: [],
  proxies: [],
  selectedParentId: null,
  selectedAccountIds: new Set(),
  activeJobId: null,
  logFilter: "all",
  logFollow: true,
  identityOpen: false,
  progressOpen: true,
  assignmentNonce: 0,
  lastResults: [],
  lastLogs: [],
};

const adminURL = (path) => `/admin${path}`;

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

function showToast(message, isError = false) {
  const el = $("#toast");
  el.textContent = message;
  el.classList.toggle("is-error", !!isError);
  el.classList.add("is-visible");
  clearTimeout(showToast._t);
  showToast._t = setTimeout(() => el.classList.remove("is-visible"), 3200);
}

async function requestJson(url, options = {}) {
  const response = await fetch(adminURL(url), options);
  const payload = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(payload.error || `请求失败 (${response.status})`);
  return payload;
}

async function loadCurrentActor() {
  const actor = await requestJson("/api/me");
  const role = String(actor.role || "unknown").toLowerCase();
  $("#current-username").textContent = actor.username || "--";
  $("#current-role").textContent = role;
  $("#current-capability").textContent = role === "admin"
    ? "admin 后台账号可直接网页供货 · supplier Key 仅限 viewer/operator"
    : `${actor.can_supply ? "可网页供货" : "无网页供货权限"} · supplier Key 仅限 viewer/operator`;
}

function formatTime(value) {
  if (!value) return "--";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString("zh-CN", { timeZone: "Asia/Shanghai", hour12: false });
}

function statusBadge(text, kind = "muted") {
  const span = document.createElement("span");
  span.className = `badge ${kind}`;
  span.textContent = text || "--";
  return span;
}

function switchTab(tab) {
  state.tab = tab;
  $$(".top-tab").forEach((btn) => btn.classList.toggle("is-active", btn.dataset.tab === tab));
  $$(".page").forEach((page) => page.classList.toggle("is-active", page.dataset.page === tab));
  if (tab === "accounts" || tab === "request") loadAccounts();
  if (tab === "team") loadParents();
  if (tab === "proxies") loadProxies();
  if (tab === "request") loadRequestConfig();
}

/* ---------- data loaders ---------- */

async function loadOverview() {
  try {
    const data = await requestJson("/api/overview");
    const pill = $("#conn-pill");
    if (pill) {
      pill.classList.remove("is-down");
      pill.innerHTML = "<i></i>Redis 在线";
    }
    return data;
  } catch (error) {
    const pill = $("#conn-pill");
    if (pill) {
      pill.classList.add("is-down");
      pill.innerHTML = "<i></i>离线";
    }
    throw error;
  }
}

async function loadAccounts() {
  const accounts = await requestJson("/api/accounts");
  state.accounts = Array.isArray(accounts) ? accounts : [];
  renderAccounts();
  renderIdentityPreview();
  updatePrepBar();
}

async function loadParents() {
  const parents = await requestJson("/api/parents");
  state.parents = Array.isArray(parents) ? parents : [];
  if (!state.selectedParentId && state.parents[0]) state.selectedParentId = state.parents[0].id;
  renderParents();
}

async function loadProxies() {
  const proxies = await requestJson("/api/seeds");
  state.proxies = Array.isArray(proxies) ? proxies : [];
  renderProxies();
}

async function loadRequestConfig() {
  try {
    const cfg = await requestJson("/api/request-config");
    if (cfg.workspace_id) $("#req-workspace").value = cfg.workspace_id;
    if (cfg.concurrency) $("#req-concurrency").value = cfg.concurrency;
    if (cfg.mode) $("#req-mode").value = cfg.mode;
    if (cfg.export_format) $("#req-export-format").value = cfg.export_format;
    if (cfg.country) $("#req-country").value = cfg.country;
    if (cfg.max_sid_attempts) $("#req-max-sid-attempts").value = cfg.max_sid_attempts;
    $("#req-auto-extract").checked = !!cfg.auto_extract;
    $("#req-use-stored").checked = cfg.use_stored !== false;
    $("#req-use-proxies").checked = cfg.use_stored_proxies !== false;
    state.assignmentNonce = Math.max(0, Number(cfg.assignment_offset || 0));
    syncModeLimits();
  } catch (_) {
    /* first run ok */
  }
}

function syncModeLimits() {
  const mode = $("#req-mode").value;
  const conc = $("#req-concurrency");
  if (mode === "barrier") {
    conc.max = "1000";
    if (Number(conc.value) > 1000) conc.value = "1000";
  } else {
    conc.max = "200";
    if (Number(conc.value) > 200) conc.value = "200";
  }
}

function readyAccounts() {
  // "prepared identity" = present in pool; mail match boosts readiness display
  return state.accounts.slice().sort((a, b) => a.id - b.id);
}

function updatePrepBar() {
  const total = state.accounts.length;
  const ready = readyAccounts().length;
  const pct = total ? Math.round((ready / total) * 100) : 0;
  const fill = $("#prep-fill");
  const label = $("#prep-label");
  const count = $("#identity-count");
  if (fill) fill.style.width = `${pct}%`;
  const text = `已准备 ${ready} / ${total}`;
  if (label) label.textContent = text;
  if (count) count.textContent = text;
}

/* ---------- renderers ---------- */

function renderIdentityPreview() {
  const tbody = $("#identity-tbody");
  const rows = readyAccounts();
  if (!rows.length) {
    tbody.innerHTML = '<tr><td class="empty" colspan="7">加载账号池后显示身份预览</td></tr>';
    return;
  }
  // reassignment nonce only shuffles display order cue
  const rotated = rows.slice(state.assignmentNonce % Math.max(rows.length, 1)).concat(rows.slice(0, state.assignmentNonce % Math.max(rows.length, 1)));
  tbody.replaceChildren(
    ...rotated.map((acc) => {
      const tr = document.createElement("tr");
      const mail = acc.mail_matched ? statusBadge("已匹配", "ok") : statusBadge("未匹配", "muted");
      const open = statusBadge(acc.status_label || acc.latest_status || "--", acc.latest_status === "failed" ? "bad" : "ok");
      const auth = acc.authorized ? statusBadge("已授权", "ok") : statusBadge("未授权", "muted");
      const identity = statusBadge("Ready", "run");
      tr.innerHTML = `<td></td><td></td><td></td><td></td><td></td><td></td><td></td>`;
      const cells = tr.children;
      cells[0].textContent = acc.email || "--";
	  cells[1].textContent = acc.workspace_id || "--";
	  cells[2].replaceChildren(mail);
	  cells[3].textContent = acc.latest_workspace || "--";
	  cells[4].replaceChildren(open);
	  cells[5].replaceChildren(auth);
	  cells[6].replaceChildren(identity);
      return tr;
    }),
  );
}

function accountMatches(acc, q) {
  if (!q) return true;
  const hay = `${acc.email || ""} ${acc.workspace_id || ""} ${acc.latest_workspace || ""}`.toLowerCase();
  return hay.includes(q.toLowerCase());
}

function renderAccounts() {
  const tbody = $("#account-tbody");
  const q = ($("#account-search")?.value || "").trim();
  const list = state.accounts.filter((a) => accountMatches(a, q));
  if (!list.length) {
    tbody.innerHTML = '<tr><td class="empty" colspan="8">暂无账号数据</td></tr>';
    return;
  }
  tbody.replaceChildren(
    ...list.map((acc) => {
      const tr = document.createElement("tr");
      const check = document.createElement("input");
      check.type = "checkbox";
      check.checked = state.selectedAccountIds.has(acc.id);
      check.addEventListener("change", () => {
        if (check.checked) state.selectedAccountIds.add(acc.id);
        else state.selectedAccountIds.delete(acc.id);
      });
      const mail = acc.mail_matched ? statusBadge("已匹配", "ok") : statusBadge("无", "muted");
      const open = statusBadge(acc.status_label || "--", /fail|中断/i.test(acc.status_label || "") ? "bad" : "muted");
      const auth = acc.authorized ? statusBadge("已授权", "ok") : statusBadge("未授权", "muted");
      const actions = document.createElement("div");
      actions.className = "row-actions";
      const detailBtn = document.createElement("button");
      detailBtn.type = "button";
      detailBtn.className = "linkish";
      detailBtn.textContent = "详情";
      detailBtn.addEventListener("click", () => openAccount(acc.id));
      const delBtn = document.createElement("button");
      delBtn.type = "button";
      delBtn.className = "linkish";
      delBtn.textContent = "删除";
      delBtn.addEventListener("click", async () => {
        if (!confirm(`删除账号 ${acc.email} / ${acc.workspace_id || "--"}?`)) return;
        await requestJson(`/api/accounts/${acc.id}`, { method: "DELETE" });
        showToast("已删除");
        await loadAccounts();
      });
      actions.append(detailBtn, delBtn);
      const td0 = document.createElement("td");
      td0.append(check);
      const tds = [td0, ...Array.from({ length: 7 }, () => document.createElement("td"))];
      tds[1].textContent = acc.email || "--";
	  tds[2].textContent = acc.workspace_id || "--";
	  tds[3].replaceChildren(mail);
	  tds[4].textContent = acc.latest_workspace || "--";
	  tds[5].replaceChildren(open);
	  tds[6].replaceChildren(auth);
	  tds[7].append(actions);
      tr.append(...tds);
      return tr;
    }),
  );
}

function renderParents() {
  const tbody = $("#parent-tbody");
  if (!state.parents.length) {
    tbody.innerHTML = '<tr><td class="empty" colspan="5">暂无母号数据</td></tr>';
    $("#parent-workspace").value = "";
    return;
  }
  tbody.replaceChildren(
    ...state.parents.map((p) => {
      const tr = document.createElement("tr");
      const radio = document.createElement("input");
      radio.type = "radio";
      radio.name = "parent-select";
      radio.checked = state.selectedParentId === p.id;
      radio.addEventListener("change", () => {
        state.selectedParentId = p.id;
        $("#parent-workspace").value = p.workspace_id || "";
      });
      const del = document.createElement("button");
      del.type = "button";
      del.className = "linkish";
      del.textContent = "删除";
      del.addEventListener("click", async () => {
        if (!confirm(`删除母号 ${p.email}?`)) return;
        await requestJson(`/api/parents/${p.id}`, { method: "DELETE" });
        if (state.selectedParentId === p.id) state.selectedParentId = null;
        showToast("母号已删除");
        await loadParents();
      });
      const tds = Array.from({ length: 5 }, () => document.createElement("td"));
      tds[0].append(radio);
      tds[1].textContent = p.email || "--";
      tds[2].textContent = p.workspace_id || "--";
      tds[3].textContent = formatTime(p.updated_at);
      tds[4].append(del);
      tr.append(...tds);
      return tr;
    }),
  );
  const selected = state.parents.find((p) => p.id === state.selectedParentId) || state.parents[0];
  if (selected) {
    state.selectedParentId = selected.id;
    $("#parent-workspace").value = selected.workspace_id || "";
  }
}

function renderProxies() {
  const tbody = $("#proxy-tbody");
  if (!state.proxies.length) {
    tbody.innerHTML = '<tr><td class="empty" colspan="8">暂无 Seed</td></tr>';
    return;
  }
  tbody.replaceChildren(
    ...state.proxies.map((p) => {
      const tr = document.createElement("tr");
      const auth = p.has_auth ? statusBadge("有", "ok") : statusBadge("无", "muted");
      const probe = document.createElement("button");
      probe.type = "button";
      probe.className = "linkish";
      probe.textContent = "探针";
      probe.addEventListener("click", async () => {
        const fd = new FormData();
        fd.set("country", ($("#req-country")?.value || "JP").trim().toUpperCase());
        const res = await requestJson(`/api/seeds/${p.id}/probe`, { method: "POST", body: fd });
        const detail = [`seed=${res.seed_id}`, `country=${res.country}`, `sid=${res.sid || "--"}`, `status=${res.status_code || "--"}`].join(" ");
        showToast(res.ok ? `Seed 探针通过：${detail}` : `Seed 探针失败：${res.error || res.risk || detail}`, !res.ok);
      });
      const remove = document.createElement("button");
      remove.type = "button";
      remove.className = "linkish";
      remove.textContent = "删除";
      remove.addEventListener("click", async () => {
        if (!confirm(`删除 Seed ${p.host || p.id}？`)) return;
        await requestJson(`/api/seeds/${p.id}`, { method: "DELETE" });
        showToast("Seed 已删除");
        await loadProxies();
      });
      const cells = Array.from({ length: 8 }, () => document.createElement("td"));
      cells[0].textContent = p.id;
      cells[1].textContent = p.scheme || "--";
      cells[2].textContent = p.host || "--";
      cells[3].replaceChildren(auth);
      cells[4].textContent = p.style || "plain";
      cells[5].replaceChildren(p.rotatable ? statusBadge("是", "ok") : statusBadge("否", "muted"));
      cells[6].textContent = formatTime(p.updated_at);
      cells[7].append(probe, " / ", remove);
      tr.append(...cells);
      return tr;
    }),
  );
}

function resultKind(status) {
  if (status === "requested" || status === "joined" || status === "succeeded") return "success";
  if (status === "failed") return "failed";
  return "other";
}

function renderProgress(results) {
  state.lastResults = results || [];
  const tbody = $("#progress-tbody");
  $("#progress-count").textContent = String(state.lastResults.length);
  if (!state.lastResults.length) {
    tbody.innerHTML = '<tr><td class="empty" colspan="4">尚未开始请求</td></tr>';
    return;
  }
  tbody.replaceChildren(
    ...state.lastResults.map((item) => {
      const tr = document.createElement("tr");
      const kind = resultKind(item.status);
      const badge = statusBadge(item.status || "--", kind === "success" ? "ok" : kind === "failed" ? "bad" : "run");
      const exportBtn = document.createElement("button");
      exportBtn.type = "button";
      exportBtn.className = "linkish";
      exportBtn.textContent = "导出";
      exportBtn.disabled = kind !== "success";
      exportBtn.addEventListener("click", async () => {
        try {
          await downloadSub2ForAccounts([item.account_id]);
        } catch (e) {
          showToast(e.message, true);
        }
      });
      const tds = Array.from({ length: 4 }, () => document.createElement("td"));
      tds[0].textContent = item.email || "--";
      tds[1].replaceChildren(badge);
      tds[2].textContent = item.error || "";
      tds[3].append(exportBtn);
      tr.append(...tds);
      return tr;
    }),
  );
}

function renderLogs(lines) {
  state.lastLogs = lines || [];
  const view = $("#log-view");
  const q = ($("#log-search")?.value || "").trim().toLowerCase();
  let filtered = state.lastLogs;
  if (state.logFilter === "failed") filtered = filtered.filter((l) => /失败|fail|error|err/i.test(l));
  if (state.logFilter === "success") filtered = filtered.filter((l) => /成功|requested|joined|succeeded/i.test(l));
  if (q) filtered = filtered.filter((l) => l.toLowerCase().includes(q));
  $("#log-count").textContent = `${filtered.length}/${state.lastLogs.length}`;
  view.textContent = filtered.length ? filtered.join("\n") : "（暂无日志；任务开始后会写入 job logs）";
  if (state.logFollow) view.scrollTop = view.scrollHeight;
}

function setMonitorChips({ phase, progress, ok, bad, run }) {
  $("#chip-phase").textContent = phase || "待命";
  $("#chip-progress").textContent = progress || "0/0";
  $("#chip-ok").textContent = String(ok ?? 0);
  $("#chip-bad").textContent = String(bad ?? 0);
  $("#chip-run").textContent = String(run ?? 0);
  const total = Math.max(1, (ok || 0) + (bad || 0) + (run || 0));
  const done = (ok || 0) + (bad || 0);
  $("#monitor-fill").style.width = `${Math.min(100, Math.round((done / total) * 100))}%`;
}

/* ---------- request space actions ---------- */

function collectRequestConfigPayload() {
  return {
    workspace_id: $("#req-workspace").value.trim(),
    concurrency: Number($("#req-concurrency").value || 1),
    mode: $("#req-mode").value,
    export_format: $("#req-export-format").value,
    auto_extract: $("#req-auto-extract").checked,
    use_stored: $("#req-use-stored").checked,
    use_stored_proxies: $("#req-use-proxies").checked,
    assignment_offset: state.assignmentNonce,
    country: ($("#req-country")?.value || "JP").trim().toUpperCase(),
    max_sid_attempts: Number($("#req-max-sid-attempts")?.value || 5),
  };
}

async function saveRequestConfig() {
  const cfg = collectRequestConfigPayload();
  if (cfg.workspace_id && cfg.workspace_id.length < 3) throw new Error("Workspace ID 过短");
  const res = await requestJson("/api/request-config", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(cfg),
  });
  showToast("配置已保存");
  return res;
}

async function prepareIdentities() {
  await loadAccounts();
  await loadProxies();
  updatePrepBar();
  renderIdentityPreview();
  const n = state.accounts.length;
  if (!n) throw new Error("账号池为空，请先导入 AT 或账号");
  showToast(`身份已准备 ${n} / ${n}`);
}

async function forceReassign() {
  const cfg = await requestJson("/api/request-config/reshuffle", { method: "POST" });
  state.assignmentNonce = Math.max(0, Number(cfg.assignment_offset || 0));
  renderIdentityPreview();
  showToast(`已持久化重新分配 #${state.assignmentNonce}；后续任务会按该顺序轮转账号/代理绑定`);
}

async function warmTest() {
  await loadAccounts();
  await loadProxies();
  const ws = $("#req-workspace").value.trim();
  if (!ws) throw new Error("请填写目标空间 ID");
  const conc = Math.min(5, Math.max(1, Number($("#req-concurrency").value || 1)));
  // lightweight: start barrier with tiny concurrency using stored accounts — user can stop
  // Better: just validate config + pool readiness without firing production volume
  showToast(`预热检查：账号 ${state.accounts.length}，代理 ${state.proxies.length}，模式 ${$("#req-mode").value}，试射并发建议 ${conc}`);
  if (!state.accounts.length) throw new Error("无账号可预热");
  // Optional micro job: concurrency 1 barrier — too heavy side effect; keep dry validation
  setMonitorChips({ phase: "预热检查", progress: "0/0", ok: 0, bad: 0, run: 0 });
  renderLogs([
    `${new Date().toLocaleTimeString("zh-CN", { hour12: false })}  预热测试（本地校验）`,
    `workspace=${ws}`,
    `accounts=${state.accounts.length} proxies=${state.proxies.length}`,
    `mode=${$("#req-mode").value} concurrency_cap=${$("#req-concurrency").value} country=${$("#req-country")?.value || "JP"} sid_attempts=${$("#req-max-sid-attempts")?.value || 5}`,
    "未对上游发正式齐射；点击「开始请求」执行真实任务。",
  ]);
}

function buildJoinFormData() {
  const fd = new FormData();
  const ws = $("#req-workspace").value.trim();
  if (!ws) throw new Error("请填写目标空间 ID");
  fd.set("workspace_id", ws);
  fd.set("mode", $("#req-mode").value);
  fd.set("concurrency", String($("#req-concurrency").value || 1));
  fd.set("use_stored", String($("#req-use-stored").checked));
  fd.set("use_stored_proxies", String($("#req-use-proxies").checked));
  const tokens = $("#req-tokens").value.trim();
  if (tokens) fd.set("access_tokens", tokens);
  const proxies = $("#req-proxies").value.trim();
  if (proxies) fd.set("proxies_text", proxies);
  if ($("#req-mode").value === "barrier") {
    fd.set("wait_membership", "false");
    fd.set("retry_attempts", "0");
  } else {
    fd.set("member_timeout", "120");
    fd.set("retry_attempts", "3");
  }
	return fd;
}

async function importAccountsOnly() {
  const tokens = $("#req-tokens").value.trim();
  if (!tokens) throw new Error("请先粘贴至少一个 Access Token");
  const fd = new FormData();
  fd.set("access_tokens", tokens);
  const result = await requestJson("/api/accounts/import", { method: "POST", body: fd });
  await loadAccounts();
  showToast(`已按 Workspace ID 保存 ${result.saved || 0} 个账号`);
}

async function startRequest() {
  await saveRequestConfig();
  const fd = buildJoinFormData();
  const job = await requestJson("/api/jobs/join", { method: "POST", body: fd });
  state.activeJobId = job.id;
  $("#btn-stop").disabled = false;
  $("#btn-download-zip").disabled = true;
  setMonitorChips({ phase: "执行中", progress: "0/0", ok: 0, bad: 0, run: 0 });
  renderLogs([`${formatTime(job.created_at)}  任务已创建 ${job.id} · ${job.name}`]);
  showToast($("#req-mode").value === "barrier" ? "齐射任务已创建" : "批处理任务已创建");
  await pollActiveJob(true);
}

async function stopRequest() {
  if (!state.activeJobId) return;
  await requestJson(`/api/jobs/${state.activeJobId}/cancel`, { method: "POST" });
  showToast("已发送停止");
  await pollActiveJob(true);
}

async function pollActiveJob(force = false) {
  if (!state.activeJobId) return;
  try {
    const detail = await requestJson(`/api/jobs/${state.activeJobId}/results`);
    const job = detail.job || {};
    setMonitorChips({
      phase: detail.phase || job.status_label || job.status,
      progress: detail.progress || `${(detail.succeeded || 0) + (detail.failed || 0)}/${detail.total || 0}`,
      ok: detail.succeeded || 0,
      bad: detail.failed || 0,
      run: detail.pending || 0,
    });
    renderProgress(detail.results || []);
    const full = await requestJson(`/api/jobs/${state.activeJobId}`);
    renderLogs(full.logs || []);
    const running = job.status === "running" || job.status === "queued";
    $("#btn-stop").disabled = !running;
    if (!running) {
      $("#btn-download-zip").disabled = false;
      if ($("#req-auto-extract").checked) {
        try {
          await extractOnly();
        } catch (e) {
          showToast(`自动提取失败: ${e.message}`, true);
        }
      }
    }
  } catch (error) {
    if (force) showToast(error.message, true);
  }
}

async function downloadSub2ForAccounts(ids, asZIP = false) {
  const fd = new FormData();
  fd.set("account_ids", ids.join(","));
  const response = await fetch(adminURL(asZIP ? "/api/accounts/sub2-export-zip" : "/api/accounts/sub2-export"), { method: "POST", body: fd });
  if (!response.ok) {
    const payload = await response.json().catch(() => ({}));
    throw new Error(payload.error || `导出失败 (${response.status})`);
  }
  const blob = await response.blob();
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = `sub2-export-${Date.now()}.${asZIP ? "zip" : "json"}`;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
  showToast(asZIP ? "已开始下载 sub2 ZIP" : "已开始下载 sub2");
}

function exportableAccountIDs() {
  let ids = [...state.selectedAccountIds];
  if (!ids.length) ids = state.accounts.filter((a) => a.authorized).map((a) => a.id);
  if (!ids.length) ids = state.lastResults.filter((r) => resultKind(r.status) === "success").map((r) => r.account_id).filter(Boolean);
  if (!ids.length) throw new Error("没有可导出的已授权/成功账号，请先 Team 授权或勾选账号");
  return ids;
}

async function extractOnly() {
  const asZIP = $("#req-export-format").value === "sub2-bundle";
  await downloadSub2ForAccounts(exportableAccountIDs(), asZIP);
  $("#btn-download-zip").disabled = false;
}

async function downloadZip() {
  await downloadSub2ForAccounts(exportableAccountIDs(), true);
}

/* ---------- team / parents ---------- */

async function importParents() {
  const fd = new FormData();
  const file = $("#parent-file").files?.[0];
  if (file) fd.set("session_file", file);
  const text = $("#parent-json").value.trim();
  if (text) fd.set("parent_sessions", text);
  if (!file && !text) throw new Error("请选择文件或粘贴会话 JSON");
  const res = await requestJson("/api/parents", { method: "POST", body: fd });
  showToast(`已导入 ${res.saved || 0} 个母号`);
  $("#parent-json").value = "";
  $("#parent-file").value = "";
  await loadParents();
}

async function parentAction(path, label) {
  if (!state.selectedParentId) throw new Error("请先选择母号");
  const ws = $("#parent-workspace").value.trim();
  if (!ws) throw new Error("母号未绑定 Workspace");
  const fd = new FormData();
  fd.set("workspace_id", ws);
  if (path.includes("change-chatgpt-seats")) fd.set("concurrency", "20");
  const res = await requestJson(`/api/parents/${state.selectedParentId}/${path}`, { method: "POST", body: fd });
  showToast(res.message || label || "完成");
  if (res.id || res.kind === "seat_change") {
    // seat change returns job
    if (res.id) {
      state.activeJobId = res.id;
      switchTab("request");
      await pollActiveJob(true);
    }
  }
}

/* ---------- accounts team auth / mail / proxies ---------- */

async function importMail() {
  const fd = new FormData();
  const path = $("#mail-path").value.trim();
  const text = $("#mail-text").value.trim();
  if (path) fd.set("mail_credentials_path", path);
  if (text) fd.set("mail_credentials_text", text);
  if (!path && !text) throw new Error("请填写路径或粘贴令牌");
  const res = await requestJson("/api/mail-credentials/import", { method: "POST", body: fd });
  showToast(`导入 ${res.imported}，匹配 ${res.matched}`);
  await loadAccounts();
}

async function importProxies() {
  const text = $("#proxy-import-text").value.trim();
  if (!text) throw new Error("请粘贴 Seed 列表");
  const fd = new FormData();
  fd.set("seeds_text", text);
  const res = await requestJson("/api/seeds", { method: "POST", body: fd });
  showToast(`已导入 ${res.imported} 条 Seed`);
  $("#proxy-import-text").value = "";
  await loadProxies();
}

async function startTeamAuth() {
  const ids = [...state.selectedAccountIds];
  if (!ids.length) throw new Error("请勾选已匹配邮箱令牌的账号");
  const ws = $("#team-auth-ws").value.trim();
  if (!ws) throw new Error("请填写 Team Workspace ID");
  const fd = new FormData();
  fd.set("workspace_id", ws);
  fd.set("account_ids", ids.join(","));
  fd.set("concurrency", $("#team-auth-conc").value || "5");
  fd.set("retries", $("#team-auth-retries").value || "2");
  const job = await requestJson("/api/jobs/team-auth", { method: "POST", body: fd });
  state.activeJobId = job.id;
  switchTab("request");
  showToast("Team 授权任务已创建");
  await pollActiveJob(true);
}

async function openAccount(id) {
  const profile = await requestJson(`/api/accounts/${id}`);
  const dialog = $("#account-dialog");
  $("#account-dialog-title").textContent = profile.account?.email || `账号 #${id}`;
  const meta = $("#account-dialog-meta");
  meta.replaceChildren();
  [profile.account?.status_label, profile.account?.latest_workspace, formatTime(profile.account?.updated_at)]
    .filter(Boolean)
    .forEach((t) => {
      const s = document.createElement("span");
      s.className = "chip";
      s.textContent = t;
      meta.append(s);
    });
  const body = $("#account-history-body");
  const history = profile.history || [];
  if (!history.length) body.innerHTML = '<tr><td class="empty" colspan="4">无历史</td></tr>';
  else {
    body.replaceChildren(
      ...history.map((h) => {
        const tr = document.createElement("tr");
        tr.innerHTML = `<td>${h.workspace_id || ""}</td><td>${h.status_label || h.status || ""}</td><td>${formatTime(h.created_at)}</td><td>${h.error || ""}</td>`;
        return tr;
      }),
    );
  }
  dialog.showModal();
}

async function deleteSelectedAccounts() {
  const ids = [...state.selectedAccountIds];
  if (!ids.length) throw new Error("未选择账号");
  if (!confirm(`删除选中的 ${ids.length} 个账号？`)) return;
  const fd = new FormData();
  fd.set("account_ids", ids.join(","));
  await requestJson("/api/accounts", { method: "DELETE", body: fd });
  state.selectedAccountIds.clear();
  showToast("已批量删除");
  await loadAccounts();
}

/* ---------- wiring ---------- */

function bindUI() {
  $$(".top-tab").forEach((btn) => btn.addEventListener("click", () => switchTab(btn.dataset.tab)));
  $("#global-refresh")?.addEventListener("click", () => refreshAll(false));
  $("#request-refresh")?.addEventListener("click", () => refreshAll(false));
  $("#req-mode")?.addEventListener("change", syncModeLimits);

	$("#btn-save-config")?.addEventListener("click", () => saveRequestConfig().catch((e) => showToast(e.message, true)));
	$("#btn-import-accounts")?.addEventListener("click", () => importAccountsOnly().catch((e) => showToast(e.message, true)));
	$("#btn-prepare")?.addEventListener("click", () => prepareIdentities().catch((e) => showToast(e.message, true)));
  $("#btn-reassign")?.addEventListener("click", () => forceReassign().catch((e) => showToast(e.message, true)));
  $("#btn-warm-test")?.addEventListener("click", () => warmTest().catch((e) => showToast(e.message, true)));
  $("#btn-start-request")?.addEventListener("click", () => startRequest().catch((e) => showToast(e.message, true)));
  $("#btn-extract-only")?.addEventListener("click", () => extractOnly().catch((e) => showToast(e.message, true)));
  $("#btn-stop")?.addEventListener("click", () => stopRequest().catch((e) => showToast(e.message, true)));
  $("#btn-download-zip")?.addEventListener("click", () => downloadZip().catch((e) => showToast(e.message, true)));

  $("#identity-toggle")?.addEventListener("click", () => {
    state.identityOpen = !state.identityOpen;
    $("#identity-body")?.classList.toggle("is-collapsed", !state.identityOpen);
    $("#identity-expand").textContent = state.identityOpen ? "收起" : "展开";
  });
  $("#progress-collapse")?.addEventListener("click", () => {
    state.progressOpen = !state.progressOpen;
    $("#progress-wrap")?.classList.toggle("is-hidden", !state.progressOpen);
    $("#progress-collapse").textContent = state.progressOpen ? "收起" : "展开";
  });

  $$("#log-filter .seg-btn").forEach((btn) =>
    btn.addEventListener("click", () => {
      state.logFilter = btn.dataset.filter;
      $$("#log-filter .seg-btn").forEach((b) => b.classList.toggle("is-active", b === btn));
      renderLogs(state.lastLogs);
    }),
  );
  $("#log-search")?.addEventListener("input", () => renderLogs(state.lastLogs));
  $("#log-follow")?.addEventListener("change", (e) => {
    state.logFollow = e.target.checked;
  });
  $("#log-copy")?.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText($("#log-view").textContent || "");
      showToast("日志已复制");
    } catch {
      showToast("复制失败", true);
    }
  });

  $("#team-refresh")?.addEventListener("click", () => loadParents().catch((e) => showToast(e.message, true)));
  $("#parent-import")?.addEventListener("click", () => importParents().catch((e) => showToast(e.message, true)));
  $("#enable-auto-auth")?.addEventListener("click", () => parentAction("enable-auto-auth", "自动授权已开通").catch((e) => showToast(e.message, true)));
  $("#set-default-seat")?.addEventListener("click", () => parentAction("set-default-chatgpt-seat", "默认席位已设置").catch((e) => showToast(e.message, true)));
  $("#change-seats")?.addEventListener("click", () => {
    if (!confirm("确认批量把 usage_based 改为 default？")) return;
    parentAction("change-chatgpt-seats", "席位转换任务已创建").catch((e) => showToast(e.message, true));
  });

  $("#accounts-refresh")?.addEventListener("click", () => loadAccounts().catch((e) => showToast(e.message, true)));
  $("#accounts-delete")?.addEventListener("click", () => deleteSelectedAccounts().catch((e) => showToast(e.message, true)));
  $("#account-search")?.addEventListener("input", renderAccounts);
  $("#account-check-all")?.addEventListener("change", (e) => {
    const on = e.target.checked;
    state.accounts.forEach((a) => {
      if (on) state.selectedAccountIds.add(a.id);
      else state.selectedAccountIds.delete(a.id);
    });
    renderAccounts();
  });
  $("#select-matched")?.addEventListener("click", () => {
    state.accounts.filter((a) => a.mail_matched).forEach((a) => state.selectedAccountIds.add(a.id));
    renderAccounts();
    showToast("已选择全部接码匹配账号");
  });
  $("#download-sub2")?.addEventListener("click", () => {
    const ids = [...state.selectedAccountIds];
    downloadSub2ForAccounts(ids).catch((e) => showToast(e.message, true));
  });
  $("#start-team-auth")?.addEventListener("click", () => startTeamAuth().catch((e) => showToast(e.message, true)));

  $("#proxies-refresh")?.addEventListener("click", () => loadProxies().catch((e) => showToast(e.message, true)));
  $("#proxy-import")?.addEventListener("click", () => importProxies().catch((e) => showToast(e.message, true)));
  $("#mail-import")?.addEventListener("click", () => importMail().catch((e) => showToast(e.message, true)));

  $("#account-dialog-close")?.addEventListener("click", () => $("#account-dialog").close());
  $("#account-dialog-done")?.addEventListener("click", () => $("#account-dialog").close());
}

async function refreshAll(silent = true) {
  try {
    await Promise.all([loadOverview(), loadCurrentActor()]);
    await Promise.all([loadAccounts(), loadParents(), loadProxies(), loadRequestConfig()]);
    if (state.activeJobId) await pollActiveJob(false);
    if (!silent) showToast("已刷新");
  } catch (error) {
    if (!silent) showToast(error.message, true);
  }
}

bindUI();
switchTab("request");
refreshAll(true);
setInterval(() => {
  loadOverview().catch(() => {});
  if (state.activeJobId) pollActiveJob(false);
}, 1600);
