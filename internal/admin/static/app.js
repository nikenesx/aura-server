"use strict";

// The operator's dashboard. Reads /admin/api/overview every 30 seconds.
(function () {
  const REFRESH_MS = 30000;
  const $ = (id) => document.getElementById(id);
  let timer = null;

  const STATUS = {
    uploading: "загружается",
    queued: "в очереди",
    transcribing: "расшифровка",
    roles: "роли",
    writing_card: "карточка",
    done: "готово",
    failed: "ошибка",
  };
  const SERVERS = [
    ["api", "API"],
    ["db", "База данных"],
    ["s3", "Хранилище S3"],
    ["asr", "ASR (GPU)"],
    ["llm", "LLM (GPU)"],
  ];

  // --- formatting -------------------------------------------------------

  const tz = "Europe/Moscow";
  const fmtTime = new Intl.DateTimeFormat("ru-RU", { timeZone: tz, hour: "2-digit", minute: "2-digit" });
  const fmtDateTime = new Intl.DateTimeFormat("ru-RU", { timeZone: tz, day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit" });
  const fmtDay = new Intl.DateTimeFormat("ru-RU", { timeZone: "UTC", day: "numeric", month: "short" });

  function esc(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  }
  function dur(sec) {
    if (sec == null || !isFinite(sec) || sec <= 0) return "—";
    sec = Math.round(sec);
    if (sec < 60) return sec + " с";
    const m = Math.floor(sec / 60);
    if (m < 10) return m + " мин" + (sec % 60 ? " " + (sec % 60) + " с" : "");
    if (m < 60) return m + " мин";
    const h = Math.floor(m / 60);
    if (h < 10) return h + " ч" + (m % 60 ? " " + (m % 60) + " мин" : "");
    if (h < 48) return h + " ч";
    return Math.floor(h / 24) + " дн";
  }
  function ago(iso) {
    if (!iso) return "никогда";
    const sec = (Date.now() - new Date(iso).getTime()) / 1000;
    if (sec < 60) return "только что";
    return dur(sec).replace(/ \d+ с$/, "") + " назад";
  }
  function when(iso) {
    if (!iso) return "—";
    const d = new Date(iso);
    const today = new Date().toLocaleDateString("ru-RU", { timeZone: tz });
    return d.toLocaleDateString("ru-RU", { timeZone: tz }) === today ? fmtTime.format(d) : fmtDateTime.format(d);
  }
  function mb(bytes) {
    return bytes ? (bytes / 1048576).toFixed(1) + " МБ" : "—";
  }
  function statusPill(cls, text) {
    return `<span class="status ${cls}"><i class="dot" aria-hidden="true"></i>${esc(text)}</span>`;
  }

  // --- data -------------------------------------------------------------

  async function load() {
    let resp;
    try {
      resp = await fetch("/admin/api/overview", { credentials: "same-origin", cache: "no-store" });
    } catch (e) {
      showError("API не отвечает: " + e.message);
      renderServers(null);
      return;
    }
    if (resp.status === 401) {
      showLogin();
      return;
    }
    if (!resp.ok) {
      showError("Ошибка сервера: " + resp.status);
      return;
    }
    const data = await resp.json();
    $("load-error").hidden = true;
    showDash();
    render(data);
  }

  function showError(text) {
    const el = $("load-error");
    el.textContent = text;
    el.hidden = false;
  }
  function showLogin() {
    stop();
    $("dash").hidden = true;
    $("login").hidden = false;
    $("token").focus();
  }
  function showDash() {
    $("login").hidden = true;
    $("dash").hidden = false;
  }
  function start() {
    stop();
    timer = setInterval(load, REFRESH_MS);
  }
  function stop() {
    if (timer) clearInterval(timer);
    timer = null;
  }

  // --- render -----------------------------------------------------------

  function render(d) {
    $("updated").textContent = "Обновлено " + fmtTime.format(new Date(d.generated_at)) + " МСК · автообновление каждые 30 с";
    renderNow(d.summary, d.gpu);
    renderServers(d);
    renderKpis(d.summary);
    renderChart(d.days);
    renderFeed(d.appointments);
    renderClinics(d.clinics);
    renderUsers(d.users);
    renderAlerts(d.alerts);
  }

  function renderNow(s, gpu) {
    const working = s.processing + s.queued + s.uploading;
    const el = $("now-badge");
    if (working > 0 || (gpu && gpu.busy)) {
      el.innerHTML = statusPill("s-ok", "Сейчас идёт обработка: " + working);
    } else if (s.online_users > 0) {
      el.innerHTML = statusPill("s-ok", "Онлайн врачей: " + s.online_users);
    } else {
      el.innerHTML = statusPill("s-off", "Сейчас тихо");
    }
  }

  function renderServers(d) {
    const h = d && d.health;
    const tiles = SERVERS.map(([key, name]) => {
      let cls = "s-off", text = "не проверяется", sub = "";
      if (key === "api") {
        if (d) {
          cls = "s-ok"; text = "работает";
          sub = "версия " + esc(d.server.revision) + " · аптайм " + dur(d.server.uptime_sec);
        } else {
          cls = "s-bad"; text = "не отвечает";
        }
      } else if (h) {
        const v = h[key];
        if (v === "ok") { cls = "s-ok"; text = "работает"; }
        else if (v === "unavailable") { cls = "s-bad"; text = "недоступен"; }
        else if (v === "disabled") { text = "выключен"; }
        if (key === "asr" && d.gpu && d.gpu.known) {
          sub = d.gpu.busy ? "распознаёт: " + Math.round(d.gpu.progress * 100) + "%" : "свободен";
        }
      }
      return `<div class="tile server"><div class="label">${esc(name)}</div>
        <div class="value">${statusPill(cls, text)}</div><div class="sub">${sub || "&nbsp;"}</div></div>`;
    });
    $("servers").innerHTML = tiles.join("");
  }

  function tile(label, value, sub) {
    return `<div class="tile"><div class="label">${esc(label)}</div><div class="value">${esc(value)}</div>
      <div class="sub">${sub ? esc(sub) : "&nbsp;"}</div></div>`;
  }

  function renderKpis(s) {
    const failedToday = s.failed_today + s.card_failed_today;
    const queueSub = s.oldest_queued_at ? "ждёт с " + when(s.oldest_queued_at) : (s.uploading ? "загружается: " + s.uploading : "");
    $("kpis").innerHTML = [
      tile("Сегодня", s.today, "готово " + s.done_today + (failedToday ? " · с ошибкой " + failedToday : "")),
      tile("В работе сейчас", s.processing + s.queued, (s.queued ? "в очереди " + s.queued + (queueSub ? " · " + queueSub : "") : queueSub)),
      tile("За 7 дней", s.week, "всего " + s.total),
      tile("Последний приём", s.last_appointment_at ? when(s.last_appointment_at) : "—", s.last_appointment_at ? ago(s.last_appointment_at) : ""),
      tile("Онлайн врачей", s.online_users, "приложение открыто"),
      tile("Обработка, сред.", dur(s.avg_processing_sec), "за 7 дней"),
      tile("Длина записи, сред.", dur(s.avg_recording_sec), "за 7 дней"),
      tile("Загрузка после приёма", dur(s.avg_upload_delay_sec), "сред. задержка, 7 дней"),
    ].join("");
  }

  function renderChart(days) {
    const el = $("chart");
    const W = Math.max(el.clientWidth, 320), H = 220;
    const pad = { l: 32, r: 8, t: 10, b: 24 };
    const max = Math.max(4, ...days.map((d) => d.total));
    const step = niceStep(max);
    const top = Math.ceil(max / step) * step;
    const iw = W - pad.l - pad.r, ih = H - pad.t - pad.b;
    const bw = iw / days.length;
    const barW = Math.max(3, Math.min(28, bw - 4));
    const y = (v) => pad.t + ih - (v / top) * ih;
    const parts = [`<svg viewBox="0 0 ${W} ${H}" role="img" aria-label="Приёмы по дням за 30 дней">`];
    for (let v = 0; v <= top; v += step) {
      parts.push(`<line class="grid-line" x1="${pad.l}" x2="${W - pad.r}" y1="${y(v)}" y2="${y(v)}"/>`);
      parts.push(`<text class="axis" x="${pad.l - 6}" y="${y(v) + 4}" text-anchor="end">${v}</text>`);
    }
    days.forEach((d, i) => {
      const x = pad.l + i * bw + (bw - barW) / 2;
      const other = d.total - d.done - d.failed; // still in the pipeline
      const done = d.done + other;
      // Done at the baseline, failures stacked on top with a 2px surface gap.
      if (done > 0) parts.push(bar(x, y(done), barW, y(0) - y(done), "done", d.failed === 0));
      if (d.failed > 0) {
        const base = done > 0 ? y(done) - 2 : y(0);
        const h = (d.failed / top) * ih - (done > 0 ? 2 : 0);
        parts.push(bar(x, base - Math.max(h, 2), barW, Math.max(h, 2), "failed", true));
      }
      const every = Math.ceil(days.length / 8);
      const last = days.length - 1;
      if ((i % every === 0 && last - i >= every / 2) || i === last) {
        parts.push(`<text class="axis" x="${x + barW / 2}" y="${H - 6}" text-anchor="middle">${fmtDay.format(new Date(d.day + "T00:00:00Z"))}</text>`);
      }
      parts.push(`<rect class="hit" data-i="${i}" x="${pad.l + i * bw}" y="${pad.t}" width="${bw}" height="${ih}"/>`);
    });
    parts.push("</svg>");
    el.innerHTML = parts.join("");
    el.querySelectorAll(".hit").forEach((r) => {
      const d = days[+r.dataset.i];
      r.addEventListener("mousemove", (e) => showTip(e,
        fmtDay.format(new Date(d.day + "T00:00:00Z")) + "\nВсего: " + d.total + "\nГотово: " + d.done + "\nС ошибкой: " + d.failed));
      r.addEventListener("mouseleave", hideTip);
    });
  }

  // bar draws a rect with 4px rounded top corners when it ends the stack.
  function bar(x, y, w, h, cls, roundTop) {
    if (h <= 0) return "";
    const r = roundTop ? Math.min(4, w / 2, h) : 0;
    return `<path class="${cls}" d="M${x},${y + h} V${y + r} Q${x},${y} ${x + r},${y} H${x + w - r} Q${x + w},${y} ${x + w},${y + r} V${y + h} Z"/>`;
  }

  function niceStep(max) {
    const raw = max / 4;
    const p = Math.pow(10, Math.floor(Math.log10(raw)));
    for (const m of [1, 2, 5, 10]) if (raw <= m * p) return m * p;
    return 10 * p;
  }

  function showTip(e, text) {
    const t = $("tip");
    t.textContent = text;
    t.hidden = false;
    const x = Math.min(e.clientX + 14, window.innerWidth - t.offsetWidth - 8);
    t.style.left = x + "px";
    t.style.top = (e.clientY + 14) + "px";
  }
  function hideTip() {
    $("tip").hidden = true;
  }

  function table(id, head, rows, empty) {
    const el = $(id);
    if (!rows.length) {
      el.innerHTML = `<tbody><tr><td class="empty">${esc(empty)}</td></tr></tbody>`;
      return;
    }
    el.innerHTML = "<thead><tr>" + head.map(([t, cls]) => `<th class="${cls || ""}">${esc(t)}</th>`).join("") +
      "</tr></thead><tbody>" + rows.join("") + "</tbody>";
  }

  function apptStatus(a) {
    if (a.status === "failed") return statusPill("s-bad", "ошибка");
    if (a.status === "done" && a.card_error) return statusPill("s-bad", "нет карточки");
    if (a.status === "done") return statusPill("s-ok", "готово");
    return statusPill("s-warn", (STATUS[a.status] || a.status) + (a.progress ? " " + a.progress + "%" : ""));
  }

  function renderFeed(items) {
    table("feed", [["Создан"], ["Клиника"], ["Врач"], ["Статус"], ["Запись", "num"], ["Обработка", "num"], ["Записан"], ["Размер", "num"]],
      items.map((a) => {
        const err = a.error || a.card_error;
        return `<tr><td>${when(a.created_at)}</td><td>${esc(a.clinic)}</td><td>${esc(a.user)}</td>
          <td>${apptStatus(a)}${err ? `<span class="err">${esc(err)}</span>` : ""}</td>
          <td class="num">${dur(a.duration_sec)}</td><td class="num">${dur(a.processing_sec)}</td>
          <td>${a.recorded_at ? when(a.recorded_at) : "—"}</td><td class="num">${mb(a.audio_bytes)}</td></tr>`;
      }), "Приёмов пока нет");
  }

  function renderClinics(items) {
    table("clinics", [["Клиника"], ["Врачей", "num"], ["7 дней", "num"], ["Всего", "num"], ["Последний приём"], ["VetManager"]],
      items.map((c) => `<tr><td>${esc(c.name)}${c.archived ? ' <span class="muted">(архив)</span>' : ""}</td>
        <td class="num">${c.users}</td><td class="num">${c.week}</td><td class="num">${c.total}</td>
        <td>${c.last_appointment_at ? when(c.last_appointment_at) + ' <span class="muted">· ' + ago(c.last_appointment_at) + "</span>" : "—"}</td>
        <td>${c.vetmanager ? statusPill("s-ok", "подключён") : statusPill("s-off", "нет")}</td></tr>`), "Клиник нет");
  }

  function renderUsers(items) {
    const roles = { owner: "владелец", admin: "админ", doctor: "врач" };
    table("users", [["Врач"], ["Клиника"], ["Сейчас"], ["Был в сети"], ["Приложение"], ["7 дней", "num"], ["Последний приём"], ["Вход"]],
      items.map((u) => `<tr><td>${esc(u.name)} <span class="muted">${esc(u.username)} · ${esc(roles[u.role] || u.role)}</span>
          ${u.active ? "" : ' <span class="muted">(отключён)</span>'}</td>
        <td>${esc(u.clinic)}</td>
        <td>${u.online ? statusPill("s-ok", "онлайн") : statusPill("s-off", "не в сети")}</td>
        <td>${u.last_seen_at ? ago(u.last_seen_at) : "—"}</td>
        <td>${u.app_version ? esc(u.app_version) + " · " + esc(u.platform) : '<span class="muted">старая версия</span>'}</td>
        <td class="num">${u.week}</td>
        <td>${u.last_appointment_at ? when(u.last_appointment_at) : "—"}</td>
        <td>${u.last_login_at ? when(u.last_login_at) : "—"}</td></tr>`), "Врачей нет");
  }

  function renderAlerts(items) {
    const el = $("alerts");
    if (!items.length) {
      el.innerHTML = '<li class="empty">Проблем не было с последнего перезапуска сервера</li>';
      return;
    }
    el.innerHTML = items.map((e) => `<li><span class="when">${when(e.at)}${e.sent ? " · отправлено в Telegram" : ""}</span>${esc(e.text)}</li>`).join("");
  }

  // --- events -----------------------------------------------------------

  $("login-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("login-error").textContent = "";
    const resp = await fetch("/admin/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ token: $("token").value }),
      credentials: "same-origin",
    });
    if (resp.status === 204) {
      $("token").value = "";
      await load();
      start();
    } else if (resp.status === 429) {
      $("login-error").textContent = "Слишком много попыток, подождите 15 минут";
    } else {
      $("login-error").textContent = "Неверный токен";
    }
  });
  $("logout").addEventListener("click", async () => {
    await fetch("/admin/logout", { method: "POST", credentials: "same-origin" });
    showLogin();
  });
  $("refresh").addEventListener("click", load);
  let resizeTimer;
  window.addEventListener("resize", () => {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(load, 300);
  });

  load().then(() => { if (!$("dash").hidden) start(); });
})();
