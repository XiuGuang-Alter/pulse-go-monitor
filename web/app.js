"use strict";
const $ = (id) => document.getElementById(id);
const state = {
  targets: [],
  connected: true,
  receivedAt: 0,
  freshnessSignature: "",
  filter: "all",
  search: "",
  editing: null,
  deleting: null,
  historyId: null,
  historyToken: 0,
  historyRows: [],
  cursor: 0,
  refreshing: false,
  mutating: false,
  historyBusy: false,
  ruleRows: [],
  eventOpen: false,
  eventTarget: 0,
  eventRows: [],
  eventToken: 0,
  eventBusy: false,
  eventMore: false,
  eventPaged: false,
};
const categories = {
  dns: "DNS解析",
  connection: "连接",
  tls: "TLS",
  timeout: "超时",
  http_4xx: "HTTP 4xx",
  http_5xx: "HTTP 5xx",
  http_other: "其他HTTP",
  body_read: "正文读取",
  body_too_large: "正文超限",
  assertion: "业务断言",
  input: "输入",
  unknown: "未知/旧分类",
};
const kinds = {
  ok: "正常",
  http_error: "HTTP 异常",
  timeout: "超时",
  request_error: "连接失败",
  invalid_input: "输入无效",
  assertion_failed: "断言失败",
  body_too_large: "正文超限",
};
let toastTimer;
let refreshSerial = Promise.resolve();
let refreshGeneration = 0;
function toast(message) {
  $("toast").textContent = message;
  $("toast").hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => ($("toast").hidden = true), 3500);
}
function notice(id, message = "") {
  const node = $(id);
  node.textContent = message;
  node.hidden = !message;
}
async function api(path, options = {}) {
  const timeout = AbortSignal.timeout(12000);
  const response = await fetch(path, {
    ...options,
    headers: {
      ...(options.body ? { "Content-Type": "application/json" } : {}),
      ...options.headers,
    },
    signal: options.signal
      ? AbortSignal.any([options.signal, timeout])
      : timeout,
  });
  if (!response.ok) {
    let message = "请求失败（" + response.status + "）";
    try {
      const body = await response.json();
      message = body.error || message;
    } catch {}
    throw new Error(message);
  }
  return response.status === 204 ? null : response.json();
}
function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}
function button(text, action, className = "action") {
  const node = el("button", className, text);
  node.type = "button";
  node.disabled = state.mutating;
  node.addEventListener("click", action);
  return node;
}
function date(ms) {
  return ms
    ? new Date(ms).toLocaleString("zh-CN", {
        month: "2-digit",
        day: "2-digit",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
        hour12: false,
      })
    : "尚未检查";
}
function ms(value) {
  return (
    Number(value).toLocaleString("zh-CN", { maximumFractionDigits: 1 }) + " ms"
  );
}
function badge(text, kind) {
  return el("span", "badge " + kind, text);
}
const monotonicNow = () => globalThis.performance?.now() ?? Date.now();
function currentFreshness(target) {
  if (!state.connected) return "disconnected";
  const freshness = target.freshness;
  if (!freshness) return "unknown";
  if (target.enabled && freshness.state !== "paused") {
    const elapsed = monotonicNow() - state.receivedAt;
    const validFor = freshness.valid_until - freshness.observed_at;
    if (elapsed > validFor) return "stale";
  }
  return freshness.state;
}
function currentlyHealthy(target) {
  return (
    target.enabled &&
    currentFreshness(target) === "fresh" &&
    target.latest?.kind === "ok"
  );
}
function targetState(target) {
  const freshness = currentFreshness(target);
  if (freshness === "disconnected") return ["数据未更新", "error"];
  if (!target.enabled) return ["已暂停", ""];
  if (freshness === "stale") return ["结果陈旧", "error"];
  if (freshness === "pending_configuration") return ["配置待验证", ""];
  if (freshness === "waiting") return ["等待检查", ""];
  if (freshness === "unknown") return ["状态待确认", ""];

  if (target.running) return ["检查中", "running"];
  if (!target.latest) return ["待检查", ""];
  return [
    (kinds[target.latest.kind] || "未知") +
      (target.freshness?.reason === "queued" ? " · 等待检查" : ""),
    target.latest.kind === "ok" ? "ok" : "error",
  ];
}
function displayURL(target) {
  return target.display_url ?? "[展示地址不可用]";
}
function matches(target) {
  if (
    state.search &&
    !`${target.name} ${displayURL(target)}`
      .toLowerCase()
      .includes(state.search.toLowerCase())
  )
    return false;
  return (
    state.filter === "all" ||
    (state.filter === "paused" && !target.enabled) ||
    (state.filter === "healthy" && currentlyHealthy(target)) ||
    (state.filter === "error" &&
      target.enabled &&
      target.latest &&
      target.latest.kind !== "ok")
  );
}
function freshnessSignature() {
  return state.targets.map(currentFreshness).join(",");
}
function render() {
  state.freshnessSignature = freshnessSignature();
  $("add-target").disabled = state.mutating;
  const targets = state.targets;
  const enabled = targets.filter((target) => target.enabled);
  const healthy = enabled.filter(currentlyHealthy);
  const failed = enabled.filter(
    (target) => target.latest && target.latest.kind !== "ok",
  );
  $("metric-total").textContent = targets.length;
  $("metric-enabled").textContent =
    `${enabled.length} 个已启用 · ${targets.length - enabled.length} 个已暂停`;
  $("metric-healthy").textContent = healthy.length;
  $("metric-errors").textContent = failed.length;
  $("nav-errors").textContent = failed.length;
  const samples = targets.reduce(
    (count, target) => count + target.stats.samples,
    0,
  );
  const totalLatency = targets.reduce(
    (total, target) => total + target.stats.average_ms * target.stats.samples,
    0,
  );
  $("metric-latency").textContent = samples ? ms(totalLatency / samples) : "—";
  const shown = targets.filter(matches);
  $("target-count").textContent = shown.length;
  $("targets").replaceChildren();
  for (const target of shown) {
    const row = el("tr");
    const name = el("td");
    const title = button(
      target.name,
      () => openHistory(target),
      "target-title",
    );
    title.title = "查看检查历史";
    name.append(title, el("span", "target-url", displayURL(target)));
    name.lastChild.title = displayURL(target);
    row.append(name);
    const status = el("td");
    status.dataset.label = "当前状态";
    status.append(badge(...targetState(target)));
    row.append(status);
    const latency = el("td");
    latency.dataset.label = "最近响应";
    latency.append(
      el("span", "number", target.latest ? ms(target.latest.duration_ms) : "—"),
      el(
        "span",
        "cell-sub",
        `每 ${target.interval_seconds} 秒 · 超时 ${target.timeout_seconds} 秒`,
      ),
    );
    row.append(latency);
    const availability = el("td");
    availability.dataset.label = "样本可用率";
    availability.append(
      el(
        "span",
        "number",
        target.stats.samples ? target.stats.availability.toFixed(1) + "%" : "—",
      ),
      el("span", "cell-sub", `${target.stats.samples} 条保留记录`),
    );
    row.append(availability);
    const checked = el("td");
    checked.dataset.label = "最近检查";
    checked.append(
      el(
        "span",
        "number",
        target.latest ? date(target.latest.checked_at) : "尚未检查",
      ),
      el("span", "cell-sub", target.enabled ? "自动监测中" : "自动监测已暂停"),
    );
    row.append(checked);
    const actionsCell = el("td");
    const actions = el("div", "actions");
    const check = button(target.running ? "检查中" : "立即检查", () =>
      checkNow(target),
    );
    check.disabled = target.running || state.mutating;
    actions.append(
      check,
      button("历史", () => openHistory(target)),
      button("编辑", () => openForm(target)),
      button(target.enabled ? "暂停" : "恢复", () => toggle(target)),
      button("删除", () => openDelete(target), "action delete"),
    );
    actionsCell.append(actions);
    row.append(actionsCell);
    $("targets").append(row);
  }
  $("empty-state").hidden = shown.length !== 0;
  $("empty-title").textContent = targets.length
    ? "没有匹配的监测目标"
    : "还没有监测目标";
  $("empty-description").textContent = targets.length
    ? "试试其他关键词或切换状态筛选。"
    : "添加一个网址，开始记录它的每一次响应。";
  $("empty-add").hidden = targets.length > 0;
  document
    .querySelectorAll("[data-filter]")
    .forEach((node) =>
      node.classList.toggle("active", node.dataset.filter === state.filter),
    );
}
function refresh() {
  // 刷新串行执行。排队或请求期间又触发刷新时，只有最新的一次能更新页面。
  const generation = ++refreshGeneration;
  const task = refreshSerial.then(async () => {
    if (generation !== refreshGeneration) return;
    state.refreshing = true;
    $("refresh").disabled = true;
    try {
      const observedAt = monotonicNow();
      const [targets, status] = await Promise.all([
        api("/api/targets"),
        api("/api/status"),
      ]);
      if (generation !== refreshGeneration) return;
      state.targets = targets;
      state.connected = true;
      state.receivedAt = observedAt;
      render();
      const health = status.monitor_health?.state ?? "unknown";
      const healthLabels = {
        starting: "监测服务启动中",
        healthy: "监测服务正常",
        idle: "监测服务空闲",
        degraded: "监测服务退化",
        unknown: "监测状态未知",
      };
      $("connection").classList.toggle(
        "offline",
        health === "degraded" || health === "unknown",
      );
      $("connection").replaceChildren(
        el("i", "status-dot"),
        document.createTextNode(
          `${healthLabels[health] ?? healthLabels.unknown} · ${status.running}/${status.concurrency}`,
        ),
      );
      const healthReasons = {
        storage_read_failed: "配置读取失败",
        storage_write_failed: "检查结果保存失败",
        scan_not_advancing: "调度扫描未持续推进",
        stopped: "调度器已停止",
      };
      notice(
        "global-error",
        health === "degraded"
          ? "监测器内部异常：" +
              (healthReasons[status.monitor_health?.reason] ?? "原因待确认")
          : "",
      );
      $("updated-at").textContent =
        "更新于 " + new Date().toLocaleTimeString("zh-CN", { hour12: false });
      if (state.historyId && !targets.some((t) => t.id === state.historyId))
        $("history-dialog").close();
    } catch (error) {
      if (generation !== refreshGeneration) return;
      state.connected = false;
      render();
      notice(
        "global-error",
        "连接监测服务失败：" +
          error.message +
          "。已有数据保留，页面将自动重试。",
      );
      $("connection").classList.add("offline");
      $("connection").textContent = "连接中断";
    } finally {
      if (generation === refreshGeneration) {
        state.refreshing = false;
        $("refresh").disabled = false;
      }
    }
  });
  refreshSerial = task.catch(() => {});
  return task;
}
async function mutateTarget(action, buttonId, errorId) {
  if (state.mutating) return;
  state.mutating = true;
  render();
  const submit = buttonId && $(buttonId);
  if (submit) submit.disabled = true;
  try {
    await action();
    await refresh();
  } catch (error) {
    if (errorId) notice(errorId, error.message);
    else toast(error.message);
  } finally {
    if (submit) submit.disabled = false;
    state.mutating = false;
    render();
  }
}
function applySavedTarget(saved) {
  const previous = state.targets.find((target) => target.id === saved.id);
  const updated = {
    ...saved,
    latest: previous?.latest ?? saved.latest,
    stats: previous?.stats ?? saved.stats,
    freshness: {
      state: "pending_configuration",
      observed_at: 0,
      valid_until: Number.MAX_SAFE_INTEGER,
    },
    running: previous?.running ?? false,
  };
  state.targets = previous
    ? state.targets.map((target) => (target.id === saved.id ? updated : target))
    : [updated, ...state.targets];
  render();
}
function input(target) {
  return {
    name: target.name,
    url: target.url,
    interval_seconds: target.interval_seconds,
    timeout_seconds: target.timeout_seconds,
    enabled: target.enabled,
  };
}
function openForm(target = null) {
  if (state.mutating) return;
  state.editing = target?.id ?? null;
  const form = $("target-form");
  form.reset();
  $("form-title").textContent = target ? "编辑监测目标" : "添加监测目标";
  const values = target
    ? input(target)
    : {
        name: "",
        url: "",
        interval_seconds: 60,
        timeout_seconds: 5,
        enabled: true,
      };
  for (const [key, value] of Object.entries(values)) {
    const field = form.elements.namedItem(key);
    if (key === "enabled") field.checked = value;
    else field.value = value;
  }
  const rules = target?.rules;
  $("rule-statuses").value = (rules?.expected_statuses ?? []).join(", ");
  const contains = encodedRuleString(rules?.body_contains ?? "");
  state.containsEncoded = contains.encoded;
  $("rule-contains").value = contains.text;
  $("rule-contains").title = contains.encoded
    ? "特殊字符使用JSON字符串编辑，请保留外层双引号和转义符"
    : "";
  $("rule-encoding-note").textContent = contains.encoded
    ? "正文含控制字符，当前以JSON字符串显示；请保留外层双引号和转义符。"
    : "";
  state.ruleRows = (rules?.json_equals ?? []).map((rule, index) => {
    const pointer = encodedRuleString(rule.pointer);
    return {
      pointer: pointer.text,
      pointerEncoded: pointer.encoded,
      expected: target.rule_values_json?.[index] ?? JSON.stringify(rule.equals),
    };
  });
  renderRuleRows();
  notice("form-error");
  $("target-dialog").showModal();
}
$("target-form").addEventListener("submit", (event) => {
  event.preventDefault();
  const fields = event.currentTarget.elements;
  return mutateTarget(
    async () => {
      notice("form-error");
      const data = {
        name: fields.namedItem("name").value,
        url: fields.namedItem("url").value,
        interval_seconds: Number(fields.namedItem("interval_seconds").value),
        timeout_seconds: Number(fields.namedItem("timeout_seconds").value),
        enabled: fields.namedItem("enabled").checked,
      };
      const rulesJSON = rulePayload();
      // 去掉基础字段末尾的右花括号，追加已保留数字原文的规则。
      const fieldsJSON = JSON.stringify(data).slice(0, -1);
      const body = `${fieldsJSON},"rules":${rulesJSON}}`;
      const saved = await api(
        state.editing ? `/api/targets/${state.editing}` : "/api/targets",
        { method: state.editing ? "PUT" : "POST", body },
      );
      applySavedTarget(saved);
      $("target-dialog").close();
      toast("监测目标已保存");
    },
    "save-target",
    "form-error",
  );
});
function encodedRuleString(value) {
  return /[\u0000-\u001f\u007f]/.test(value)
    ? { text: JSON.stringify(value), encoded: true }
    : { text: value, encoded: false };
}
function decodeRuleString(value, encoded) {
  if (!encoded) return value;
  let parsed;
  try {
    parsed = JSON.parse(value);
  } catch {
    throw Error("含控制字符的规则应填写有效JSON字符串");
  }
  if (typeof parsed !== "string")
    throw Error("含控制字符的规则应填写JSON字符串");
  return parsed;
}
function captureRuleRows() {
  return state.ruleRows.map((row) => ({
    pointer: row.pointerInput?.value ?? row.pointer,
    pointerEncoded: row.pointerEncoded,
    expected: row.valueInput?.value ?? row.expected,
  }));
}
function renderRuleRows() {
  $("json-rule-rows").replaceChildren();
  state.ruleRows.forEach((rule, index) => {
    const row = el("div", "rule-row");
    const rowNumber = index + 1;
    const pointerText = "JSON路径 " + rowNumber;
    const pointerLabel = el("label", "", pointerText);
    const pointer = el("input");
    pointer.value = rule.pointer;
    pointer.setAttribute("aria-label", pointerText);
    pointerLabel.append(pointer);
    if (rule.pointerEncoded) {
      pointerLabel.append(
        el("small", "", "控制字符：使用带双引号的JSON字符串编辑"),
      );
    }

    const valueText = "期望值 " + rowNumber;
    const valueLabel = el("label", "", valueText);
    const value = el("input");
    value.value = rule.expected;
    value.setAttribute("aria-label", valueText);
    valueLabel.append(value);
    const remove = el("button", "button subtle", "移除规则 " + rowNumber);
    remove.type = "button";
    remove.addEventListener("click", () => {
      state.ruleRows = captureRuleRows().filter((_, i) => i !== index);
      renderRuleRows();
    });

    rule.pointerInput = pointer;
    rule.valueInput = value;
    row.append(pointerLabel, valueLabel, remove);
    $("json-rule-rows").append(row);
  });
  $("add-json-rule").disabled = state.ruleRows.length >= 5;
}
$("add-json-rule").addEventListener("click", () => {
  if (state.ruleRows.length >= 5) return;
  state.ruleRows = captureRuleRows();
  state.ruleRows.push({ pointer: "", expected: "null" });
  renderRuleRows();
});
function rulePayload() {
  const statusInput = ($("rule-statuses").value ?? "").trim();
  const codes = statusInput ? statusInput.split(/[,，\s]+/) : [];
  const invalidCode = (code) =>
    !/^\d{3}$/.test(code) || Number(code) < 200 || Number(code) > 599;
  if (codes.length > 10 || codes.some(invalidCode)) {
    throw Error("状态码应为200–599，最多10个");
  }

  const assertions = captureRuleRows().map((rule, index) => {
    const ruleName = "JSON规则" + (index + 1);
    let parsedValue;
    try {
      parsedValue = JSON.parse(rule.expected);
    } catch {
      throw Error(ruleName + "：期望值应为有效JSON标量");
    }
    if (parsedValue !== null && typeof parsedValue === "object") {
      throw Error(ruleName + "：暂不支持对象或数组作为期望值");
    }
    const pointer = decodeRuleString(rule.pointer, rule.pointerEncoded);
    // JSON.parse 仅用于验证。写回输入原文，避免大整数被舍入。
    return `{"pointer":${JSON.stringify(pointer)},"equals":${rule.expected}}`;
  });

  const statusesJSON = JSON.stringify(codes.map(Number));
  const contains = decodeRuleString(
    $("rule-contains").value ?? "",
    state.containsEncoded,
  );
  return (
    `{"expected_statuses":${statusesJSON},` +
    `"body_contains":${JSON.stringify(contains)},` +
    `"json_equals":[${assertions.join(",")}]}`
  );
}
async function checkNow(target) {
  if (state.mutating) return;
  try {
    await api(`/api/targets/${target.id}/check`, { method: "POST" });
    toast("检查已开始");
    await refresh();
    setTimeout(refresh, 1200);
  } catch (error) {
    toast(error.message);
  }
}
function toggle(target) {
  return mutateTarget(async () => {
    const saved = await api(`/api/targets/${target.id}`, {
      method: "PUT",
      body: JSON.stringify({ ...input(target), enabled: !target.enabled }),
    });
    applySavedTarget(saved);
    toast(
      target.enabled ? "自动监测已暂停；在途检查仍可完成" : "自动监测已恢复",
    );
  });
}
function openDelete(target) {
  if (state.mutating) return;
  state.deleting = target;
  $("delete-description").textContent =
    `“${target.name}”及其全部历史记录将被删除，此操作无法撤销。`;
  notice("delete-error");
  $("delete-dialog").showModal();
}
$("confirm-delete").addEventListener("click", () => {
  const target = state.deleting;
  if (!target) return;
  return mutateTarget(
    async () => {
      await api(`/api/targets/${target.id}`, { method: "DELETE" });
      state.targets = state.targets.filter((item) => item.id !== target.id);
      render();
      $("delete-dialog").close();
      toast("目标及历史已删除");
    },
    "confirm-delete",
    "delete-error",
  );
});
function openHistory(target) {
  state.historyId = target.id;
  state.historyToken++;
  state.historyRows = [];
  state.cursor = 0;
  state.historyBusy = false;
  $("history-title").textContent = target.name;
  $("history-url").textContent = displayURL(target);
  $("error-categories").textContent = "正在读取保留明细错误分类…";
  $("retention-note").textContent = "正在读取保留范围…";
  $("history-rows").replaceChildren();
  $("history-chart").replaceChildren();
  $("history-empty").hidden = true;
  $("history-more").hidden = true;
  $("daily-rows").replaceChildren();
  $("daily-note").textContent = "正在读取日汇总…";
  notice("history-error");
  $("history-dialog").showModal();
  loadHistory(false);
}
async function loadHistory(more) {
  if (state.historyBusy || !state.historyId) return;
  state.historyBusy = true;
  const token = state.historyToken;
  const id = state.historyId;
  $("history-refresh").disabled = true;
  $("history-more").disabled = true;
  notice("history-error");
  try {
    const pageCursor = more ? "&before_id=" + state.cursor : "";
    const [result, daily] = await Promise.all([
      api(`/api/targets/${id}/checks?limit=50${pageCursor}`),
      more ? Promise.resolve(null) : api(`/api/targets/${id}/daily?days=30`),
    ]);
    if (token !== state.historyToken) return;
    state.historyRows = more
      ? [...state.historyRows, ...result.items]
      : result.items;
    state.cursor = result.next_before_id;
    renderHistory();
    if (daily) renderDaily(daily);
    if (!more) {
      renderRetention(result.retention);
      const categoryCounts = Object.entries(result.error_categories ?? {})
        .map(([key, count]) => (categories[key] ?? "未知") + " " + count)
        .join(" · ");
      $("error-categories").textContent =
        "错误分类（仅当前保留明细，非30日全量）：" +
        (categoryCounts || "无失败样本");
    }
    $("history-more").hidden = !state.cursor;
  } catch (error) {
    if (token === state.historyToken) notice("history-error", error.message);
  } finally {
    if (token === state.historyToken) {
      state.historyBusy = false;
      $("history-refresh").disabled = false;
      $("history-more").disabled = false;
    }
  }
}
function renderHistory() {
  $("history-rows").replaceChildren();
  $("history-empty").hidden = state.historyRows.length !== 0;
  for (const item of state.historyRows) {
    const row = el("tr");
    row.append(el("td", "", date(item.checked_at)));
    const status = el("td");
    status.append(
      badge(kinds[item.kind] || item.kind, item.kind === "ok" ? "ok" : "error"),
    );
    row.append(
      status,
      el("td", "number", item.status_code || "—"),
      el("td", "number", ms(item.duration_ms)),
      el(
        "td",
        "number",
        item.total_duration_ms == null ? "—" : ms(item.total_duration_ms),
      ),
    );
    const detail = el("td", "history-detail", item.detail);
    if (item.error_category)
      detail.append(
        el(
          "small",
          "",
          "错误分类：" + (categories[item.error_category] ?? "未知"),
        ),
      );
    detail.append(el("small", "", item.input_url));
    detail.append(
      el(
        "small",
        "",
        item.config_version == null
          ? "首版HTTP判定"
          : "配置版本 " + item.config_version + " · 按当次规则判定",
      ),
    );
    if (item.final_url !== item.input_url && item.final_url)
      detail.append(el("small", "", "最终地址：" + item.final_url));
    row.append(detail);
    $("history-rows").append(row);
  }
  const chart = $("history-chart");
  chart.replaceChildren();
  const points = state.historyRows.slice(0, 30).reverse();
  if (!points.length) return;
  const maxDuration = Math.max(...points.map((point) => point.duration_ms), 1);
  const coords = points.map((point, index) => [
    points.length === 1 ? 400 : 20 + (index * 760) / (points.length - 1),
    120 - (point.duration_ms / maxDuration) * 95,
  ]);
  const svg = (name, attributes) => {
    const node = document.createElementNS("http://www.w3.org/2000/svg", name);
    for (const [key, value] of Object.entries(attributes))
      node.setAttribute(key, value);
    return node;
  };
  chart.append(
    svg("line", { x1: 20, x2: 780, y1: 121, y2: 121, stroke: "#dfe8ed" }),
    svg("polyline", {
      points: coords.map((p) => p.join(",")).join(" "),
      fill: "none",
      stroke: "#5aa99e",
      "stroke-width": 2,
    }),
  );
  points.forEach((r, i) => {
    const dot = svg("circle", {
      cx: coords[i][0],
      cy: coords[i][1],
      r: 4,
      fill: r.kind === "ok" ? "#0b927c" : "#d28358",
    });
    const title = svg("title", {});
    title.textContent = `${date(r.checked_at)} · ${ms(r.duration_ms)} · ${kinds[r.kind] || r.kind}`;
    dot.append(title);
    chart.append(dot);
  });
}
function renderDaily(daily) {
  $("daily-note").textContent =
    "UTC自然日；" +
    new Date(daily.started_at).toLocaleString("zh-CN") +
    "开始汇总采集。按各次检查当时规则统计；无样本不代表健康，样本通过率不是全天在线率。";
  $("daily-rows").replaceChildren();
  const newestFirst = [...daily.buckets].reverse();
  for (const bucket of newestFirst) {
    const row = el("tr");
    const notes = [
      bucket.samples ? "" : "无样本",
      bucket.in_progress ? "进行中" : "",
      bucket.migration_partial ? "迁移前历史不完整" : "",
    ]
      .filter(Boolean)
      .join(" · ");
    // 接口用 null 表示缺少统计值。0% 和 0 ms 都是有效读数。
    const availability =
      bucket.availability == null ? "—" : bucket.availability.toFixed(1) + "%";
    const averageLatency =
      bucket.average_ms == null ? "—" : ms(bucket.average_ms);
    const maxLatency = bucket.max_ms == null ? "—" : ms(bucket.max_ms);
    row.append(
      el("td", "", bucket.date),
      el("td", "number", String(bucket.samples)),
      el("td", "number", availability),
      el("td", "number", averageLatency),
      el("td", "number", maxLatency),
      el("td", "", notes),
    );
    $("daily-rows").append(row);
  }
}
$("history-dialog").addEventListener("close", () => {
  state.historyId = null;
  state.historyToken++;
  state.historyBusy = false;
});
$("history-refresh").addEventListener("click", () => loadHistory(false));
$("history-more").addEventListener("click", () => loadHistory(true));
$("events-open").addEventListener("click", openEvents);
$("events-dialog").addEventListener("close", () => {
  state.eventOpen = false;
  state.eventToken++;
  state.eventBusy = false;
});
$("event-target").addEventListener("change", () => {
  state.eventTarget = Number($("event-target").value);
  state.eventToken++;
  state.eventBusy = false;
  state.eventRows = [];
  renderEvents();
  loadEvents(false);
});
$("event-refresh").addEventListener("click", () => loadEvents(false));
$("event-more").addEventListener("click", () => loadEvents(true));
$("add-target").addEventListener("click", () => openForm());
$("empty-add").addEventListener("click", () => openForm());
$("refresh").addEventListener("click", refresh);
$("help-open").addEventListener("click", () => $("help-dialog").showModal());
$("search").addEventListener("input", (event) => {
  state.search = event.target.value;
  render();
});
$("filter").addEventListener("change", (event) => {
  state.filter = event.target.value;
  render();
});
document.querySelectorAll("[data-filter]").forEach((node) =>
  node.addEventListener("click", () => {
    state.filter = node.dataset.filter;
    $("filter").value = state.filter;
    render();
  }),
);
document
  .querySelectorAll("[data-close]")
  .forEach((node) =>
    node.addEventListener("click", () => $(node.dataset.close).close()),
  );
refresh();
setInterval(() => {
  if (!document.hidden) {
    refresh();
    if (state.eventOpen && !state.eventPaged) loadEvents(false);
  }
}, 5000);

// 刷新请求尚未返回时，也按已经过的时间重新判断数据是否陈旧。
setInterval(() => {
  if (!document.hidden && state.freshnessSignature !== freshnessSignature())
    render();
}, 1000);

function renderRetention(info) {
  if (!info) {
    $("retention-note").textContent = "保留范围暂不可用";
    return;
  }
  const useHours = info.theoretical_seconds >= 7200;
  const durationValue = info.theoretical_seconds / (useHours ? 3600 : 60);
  const duration =
    durationValue.toLocaleString("zh-CN", { maximumFractionDigits: 1 }) +
    (useHours ? "小时" : "分钟");
  const actual = info.records
    ? `${info.records}条，${date(info.earliest_checked_at)} 至 ${date(info.latest_checked_at)}（本机时间）`
    : "0条，尚无明细";
  $("retention-note").textContent =
    `明细最多${info.max_records}条且最多${info.max_age_days}天，先达到的限制生效。按当前间隔理论约${duration}，不含请求耗时、停机和排队。当前保留${actual}。UTC日汇总不能还原已淘汰明细。`;
}

const notificationStates = {
  disabled: "未启用桌面提醒",
  queued: "待处理",
  sending: "处理中",
  shown: "系统报告显示",
  submitted_unconfirmed: "已提交，未收到显示反馈",
  failed: "提交失败",
  queue_full: "队列已满",
  skipped: "已跳过",
  interrupted: "处理被中断",
};
const notificationReasons = {
  configuration_changed: "目标暂停、配置改变或事件已过期",
  configuration_unavailable: "无法确认当前配置",
  notifier_unavailable: "Windows 通知区域不可用",
};

async function openEvents() {
  state.eventOpen = true;
  state.eventTarget = 0;
  state.eventRows = [];
  state.eventToken++;
  state.eventBusy = false;
  state.eventPaged = false;
  const select = $("event-target");
  select.replaceChildren();
  const all = el("option", "", "全部目标");
  all.value = "0";
  select.append(all);
  for (const target of state.targets) {
    const option = el("option", "", target.name);
    option.value = String(target.id);
    select.append(option);
  }
  select.value = "0";
  renderEvents();
  $("events-dialog").showModal();
  await loadEvents(false);
}

async function loadEvents(append = false) {
  if (!state.eventOpen || state.eventBusy) return;
  state.eventBusy = true;
  const token = ++state.eventToken;
  $("event-more").disabled = true;
  $("event-refresh").disabled = true;
  notice("event-error");
  try {
    const before =
      append && state.eventRows.length ? state.eventRows.at(-1).id : 0;
    let query = `/api/events?limit=50&target_id=${state.eventTarget}`;
    if (before) query += `&before_id=${before}`;
    const rows = await api(query);
    // 切换筛选或关闭弹窗后，忽略上一次请求的结果。
    if (token !== state.eventToken || !state.eventOpen) return;
    state.eventRows = append ? [...state.eventRows, ...rows] : rows;
    state.eventMore = rows.length === 50;
    state.eventPaged = append;
    renderEvents();
  } catch (error) {
    if (token === state.eventToken && state.eventOpen)
      notice("event-error", error.message);
  } finally {
    if (token === state.eventToken) {
      state.eventBusy = false;
      $("event-refresh").disabled = false;
      $("event-more").disabled = !state.eventMore;
    }
  }
}

function renderEvents() {
  $("event-rows").replaceChildren();
  for (const event of state.eventRows) {
    const row = el("tr");
    const kind = el("td");
    const recovered = event.kind === "recovery";
    kind.append(badge(recovered ? "恢复" : "故障", recovered ? "ok" : "error"));
    if (event.kind === "fault" && categories[event.error_category])
      kind.append(el("small", "", categories[event.error_category]));
    const status = el(
      "td",
      "",
      notificationStates[event.notification_status] || "未知状态",
    );
    if (notificationReasons[event.notification_reason])
      status.append(
        el("small", "", notificationReasons[event.notification_reason]),
      );
    row.append(
      el("td", "", date(event.occurred_at)),
      el("td", "event-name", event.target_name),
      kind,
      el("td", "number", String(event.config_version)),
      status,
    );
    $("event-rows").append(row);
  }
  $("event-empty").hidden = state.eventRows.length !== 0;
  $("event-note").textContent =
    `已加载 ${state.eventRows.length} 条。` +
    (state.eventPaged
      ? "正在查看更早记录；点击“更新最新记录”返回首页。"
      : "首页每 5 秒自动更新。");
  $("event-more").disabled = !state.eventMore;
}
