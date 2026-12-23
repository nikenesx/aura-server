"use strict";

// The operator's dashboard. Reads /admin/api/overview every 30 seconds.
(function () {
  const REFRESH_MS = 30000;
  const $ = (id) => document.getElementById(id);
  let timer = null;
  let view = location.hash === "#load" ? "load" : "overview";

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
    const url = view === "load" ? "/admin/api/load" : "/admin/api/overview";
    let resp;
    try {
      resp = await fetch(url, { credentials: "same-origin", cache: "no-store" });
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
    if (view === "load") renderLoad(data);
    else render(data);
  }

  function showView(v) {
    view = v;
    document.querySelectorAll(".tab").forEach((t) => t.setAttribute("aria-selected", String(t.dataset.view === v)));
    $("view-overview").hidden = v !== "overview";
    $("view-load").hidden = v !== "load";
    history.replaceState(null, "", v === "load" ? "#load" : "#");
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


  // --- load page ----------------------------------------------------------

  const STAGES = { transcribe: "Распознавание речи", card: "Карта и шаблон", review: "Проверка карты" };
  const fmtHour = (s) => s.slice(8, 10) + "." + s.slice(5, 7) + " " + s.slice(11, 16);
  const pct = (v) => (v == null ? "—" : Math.round(v * 100) + "%");
  const num = (v, d) => (v == null || !isFinite(v) ? "—" : v.toLocaleString("ru-RU", { maximumFractionDigits: d || 0 }));

  function renderLoad(d) {
    const last = d.gpu.length ? d.gpu[d.gpu.length - 1] : null;
    $("now-badge").innerHTML = last && last.running > 0 ? statusPill("s-ok", "Модель работает: запросов " + num(last.running)) : "";
    $("updated").textContent = "Обновлено " + fmtTime.format(new Date(d.generated_at)) + " МСК · автообновление каждые 30 с";
    $("load-note").textContent = d.first_run
      ? "Время этапов записывается с " + fmtDateTime.format(new Date(d.first_run)) + ". Чем больше приёмов, тем точнее оценка."
      : "Время этапов ещё не записано: оно появится после первого приёма, обработанного после обновления сервера.";
    renderCapacity(d.capacity, d.stages);
    renderHours(d.hours, d.capacity.target_busy);
    renderHourOfDay(d.hour_of_day, d.capacity.target_busy);
    renderStages(d.stages);
    renderGPUNow(d.gpu, d.gpu_sampling);
    renderGPU(d.gpu);
    renderClinicLoad(d.clinics);
  }

  function renderCapacity(c, stages) {
    const card = stages.find((s) => s.stage === "card");
    if (!c.known) {
      $("cap").innerHTML = tile("Приёмов в час", "—", "нужен хотя бы один приём") + tile("Минут записи в час", "—", "");
      return;
    }
    $("cap").innerHTML = [
      tile("Приёмов в час", "≈ " + num(c.per_hour), "по " + num(c.visit_min) + " минут, без заметной очереди · максимум " + num(c.max_per_hour)),
      tile("Минут записи в час", "≈ " + num(c.audio_min_per_hour), "столько записей успевает без очереди"),
      tile("Работы на приём", dur(c.visit_sec), "видеокарта на " + num(c.visit_min) + " минут записи: речь, карта, проверка"),
      tile("Самый загруженный час", pct(c.peak_busy), c.peak_hour ? fmtHour(c.peak_hour) + " · предел " + pct(c.target_busy) : "за 7 дней"),
      tile("Запас", c.headroom ? "× " + num(c.headroom, 1) : "—", "во столько раз можно поднять пик"),
      tile("Ожидание карты", card ? dur(card.p90_wait_sec) : "—", card ? "у 90% приёмов не дольше · макс. " + dur(card.max_wait_sec) : ""),
    ].join("");
  }

  // stackChart draws stacked bars (values are fractions of the hour) with the
  // no-queue limit as a dashed line.
  function stackChart(el, items, series, limit, label, labelEvery, tipText) {
    const W = Math.max(el.clientWidth, 320), H = 220;
    const pad = { l: 40, r: 8, t: 10, b: 24 };
    // Scaled to the data: while the load is low the limit line sits above the chart.
    const max = Math.max(0.08, ...items.map((it) => 1.2 * series.reduce((a, s) => a + (it[s.key] || 0), 0)));
    const top = max > 0.5 ? Math.min(1, Math.ceil(max * 4) / 4) : Math.ceil(max * 20) / 20;
    const iw = W - pad.l - pad.r, ih = H - pad.t - pad.b;
    const bw = iw / items.length;
    const barW = Math.max(1, Math.min(28, bw - (bw > 6 ? 2 : 0)));
    const y = (v) => pad.t + ih - (Math.min(v, top) / top) * ih;
    const parts = [`<svg viewBox="0 0 ${W} ${H}" role="img" aria-label="${esc(label)}">`];
    const step = top > 0.5 ? 0.25 : top > 0.2 ? 0.1 : top > 0.1 ? 0.05 : 0.02;
    for (let v = 0; v <= top + 1e-9; v += step) {
      parts.push(`<line class="grid-line" x1="${pad.l}" x2="${W - pad.r}" y1="${y(v)}" y2="${y(v)}"/>`);
      parts.push(`<text class="axis" x="${pad.l - 6}" y="${y(v) + 4}" text-anchor="end">${Math.round(v * 100)}%</text>`);
    }
    items.forEach((it, i) => {
      const x = pad.l + i * bw + (bw - barW) / 2;
      let acc = 0;
      series.forEach((s, k) => {
        const v = it[s.key] || 0;
        if (v <= 0) return;
        const last = series.slice(k + 1).every((n) => !(it[n.key] > 0));
        parts.push(bar(x, y(acc + v), barW, y(acc) - y(acc + v), s.cls, last));
        acc += v;
      });
      const lab = labelEvery(it, i);
      if (lab) parts.push(`<text class="axis" x="${x + barW / 2}" y="${H - 6}" text-anchor="middle">${esc(lab)}</text>`);
      parts.push(`<rect class="hit" data-i="${i}" x="${pad.l + i * bw}" y="${pad.t}" width="${bw}" height="${ih}"/>`);
    });
    if (limit <= top) {
      parts.push(`<line class="limit" x1="${pad.l}" x2="${W - pad.r}" y1="${y(limit)}" y2="${y(limit)}"/>`);
    } else {
      parts.push(`<text class="gap" x="${W - pad.r}" y="${pad.t + 12}" text-anchor="end">предел ${Math.round(limit * 100)}% — далеко выше графика</text>`);
    }
    parts.push("</svg>");
    el.innerHTML = parts.join("");
    el.querySelectorAll(".hit").forEach((r) => {
      const it = items[+r.dataset.i];
      r.addEventListener("mousemove", (e) => showTip(e, tipText(it)));
      r.addEventListener("mouseleave", hideTip);
    });
  }

  function renderHours(hours, limit) {
    // The stages overlap, so their bars are drawn to add up to the time the GPU
    // was busy; the tip gives each stage's own time.
    const items = hours.map((h) => {
      const sum = h.card_s + h.transcribe_s + h.review_s;
      const k = sum > 0 ? h.busy_s / sum / 3600 : 0;
      return { ...h, card: h.card_s * k, asr: h.transcribe_s * k, review: h.review_s * k };
    });
    stackChart($("hours-chart"), items,
      [{ key: "card", cls: "s-card" }, { key: "asr", cls: "s-asr" }, { key: "review", cls: "s-review" }],
      limit, "Занятость сервера по часам за 7 дней",
      (it) => (it.hour.endsWith("T00:00") ? fmtDay.format(new Date(it.hour.slice(0, 10) + "T00:00:00Z")) : ""),
      (it) => fmtHour(it.hour) + "\nПриёмов: " + it.appointments + " · записи " + num(it.audio_min, 1) + " мин" +
        "\nВидеокарта занята: " + pct(it.busy_s / 3600) + " часа" +
        "\nКарта: " + dur(it.card_s) + " · распознавание: " + dur(it.transcribe_s) + (it.review_s ? " · проверка: " + dur(it.review_s) : "") +
        (it.max_wait_sec > 1 ? "\nДольше всех ждал в очереди: " + dur(it.max_wait_sec) : ""));
  }

  function renderHourOfDay(rows, limit) {
    const by = {};
    rows.forEach((r) => (by[r.hour] = r));
    const items = [];
    for (let h = 0; h < 24; h++) {
      const r = by[h] || { hour: h, days: 0, avg_busy_s: 0, max_busy_s: 0, max_appts: 0, avg_audio_min: 0 };
      // The average sits on the baseline, the busiest hour's extra above it.
      items.push({ ...r, avg: r.avg_busy_s / 3600, max: Math.max(0, (r.max_busy_s - r.avg_busy_s) / 3600) });
    }
    stackChart($("hod-chart"), items, [{ key: "avg", cls: "s-card" }, { key: "max", cls: "s-max" }], limit,
      "Занятость видеокарты по часам дня", (it) => (it.hour % 3 === 0 ? it.hour + ":00" : ""),
      (it) => it.hour + ":00–" + (it.hour + 1) + ":00" + (it.days ? "\nДней с приёмами: " + it.days +
        "\nСредняя занятость: " + pct(it.avg_busy_s / 3600) + "\nСамая высокая: " + pct(it.max_busy_s / 3600) +
        "\nБольше всего приёмов за час: " + it.max_appts : "\nПриёмов не было"));
  }

  function renderStages(stages) {
    table("stages", [["Этап"], ["Раз", "num"], ["Время, сред.", "num"], ["90%", "num"], ["На минуту записи", "num"], ["Ожидание, 90%", "num"]],
      stages.map((s) => `<tr><td>${esc(STAGES[s.stage] || s.stage)}${s.failed ? ` <span class="muted">(ошибок ${s.failed})</span>` : ""}</td>
        <td class="num">${s.runs}</td><td class="num">${dur(s.avg_sec)}</td><td class="num">${dur(s.p90_sec)}</td>
        <td class="num">${s.sec_per_audio_min ? num(s.sec_per_audio_min, 1) + " с" : "—"}</td><td class="num">${dur(s.p90_wait_sec)}</td></tr>`),
      "Записей ещё нет");
  }

  function renderGPUNow(samples, sampling) {
    const s = samples.length ? samples[samples.length - 1] : null;
    if (!sampling || !s) {
      $("gpu-now").innerHTML = tile("Видеокарта", "—", sampling ? "первый снимок через 15 с" : "модель не настроена");
      return;
    }
    const day = samples.filter((x) => x.gpu_util != null);
    const peakUtil = day.length ? Math.max(...day.map((x) => x.gpu_util)) : null;
    const peakTps = Math.max(0, ...samples.map((x) => x.gen_tps || 0));
    $("gpu-now").innerHTML = [
      tile("Загрузка GPU", s.gpu_util == null ? "—" : Math.round(s.gpu_util) + "%", peakUtil == null ? "нет данных с GPU-сервера" : "пик за сутки " + Math.round(peakUtil) + "%"),
      tile("Запросов к модели", s.running == null ? "—" : num(s.running), s.waiting ? "ждут: " + num(s.waiting) : "очереди нет"),
      tile("Память модели", s.kv_cache == null ? "—" : pct(s.kv_cache), "KV-кэш: место под одновременные запросы"),
      tile("Скорость ответа", s.gen_tps == null ? "—" : num(s.gen_tps) + " ток/с", "пик за сутки " + num(peakTps) + " ток/с"),
      tile("Видеопамять", s.mem_used_mib == null ? "—" : num(s.mem_used_mib / 1024, 1) + " ГБ", s.mem_total_mib ? "из " + num(s.mem_total_mib / 1024, 1) + " ГБ" : ""),
      tile("Питание", s.power_w == null ? "—" : num(s.power_w) + " Вт", (s.power_limit_w ? "лимит " + num(s.power_limit_w) + " Вт" : "") + (s.temp_c != null ? " · " + num(s.temp_c) + " °C" : "")),
    ].join("");
  }

  function renderGPU(samples) {
    const el = $("gpu-chart");
    const W = Math.max(el.clientWidth, 320), H = 220;
    const pad = { l: 40, r: 40, t: 10, b: 24 };
    if (samples.length < 2) {
      el.innerHTML = `<svg viewBox="0 0 ${W} ${H}"><text class="gap" x="${W / 2}" y="${H / 2}" text-anchor="middle">Снимков пока мало</text></svg>`;
      return;
    }
    const t0 = new Date(samples[0].at).getTime(), t1 = new Date(samples[samples.length - 1].at).getTime();
    const iw = W - pad.l - pad.r, ih = H - pad.t - pad.b;
    const x = (t) => pad.l + ((t - t0) / Math.max(1, t1 - t0)) * iw;
    const y = (v) => pad.t + ih - (Math.min(v, 100) / 100) * ih;
    const maxReq = Math.max(4, ...samples.map((s) => s.running || 0));
    const yr = (v) => pad.t + ih - (v / maxReq) * ih;
    const parts = [`<svg viewBox="0 0 ${W} ${H}" role="img" aria-label="Загрузка видеокарты за сутки">`];
    for (let v = 0; v <= 100; v += 25) {
      parts.push(`<line class="grid-line" x1="${pad.l}" x2="${W - pad.r}" y1="${y(v)}" y2="${y(v)}"/>`);
      parts.push(`<text class="axis" x="${pad.l - 6}" y="${y(v) + 4}" text-anchor="end">${v}%</text>`);
      parts.push(`<text class="axis" x="${W - pad.r + 6}" y="${y(v) + 4}">${num((v / 100) * maxReq, maxReq < 8 ? 1 : 0)}</text>`);
    }
    // A gap of over a minute between snapshots (a restart, the server down) breaks the line.
    const line = (get, scale, cls) => {
      let d = "", prev = null;
      samples.forEach((s) => {
        const v = get(s), t = new Date(s.at).getTime();
        if (v == null) { prev = null; return; }
        d += (prev == null || t - prev > 60000 ? "M" : "L") + x(t).toFixed(1) + "," + scale(v).toFixed(1);
        prev = t;
      });
      return d ? `<path class="${cls}" d="${d}"/>` : "";
    };
    parts.push(line((s) => s.gpu_util, y, "l-card"));
    parts.push(line((s) => (s.kv_cache == null ? null : s.kv_cache * 100), y, "l-asr"));
    parts.push(line((s) => s.running, yr, "l-review"));
    for (let k = 0; k <= 6; k++) {
      const t = t0 + ((t1 - t0) * k) / 6;
      parts.push(`<text class="axis" x="${x(t)}" y="${H - 6}" text-anchor="middle">${fmtTime.format(new Date(t))}</text>`);
    }
    parts.push(`<rect class="hit" x="${pad.l}" y="${pad.t}" width="${iw}" height="${ih}"/>`);
    parts.push("</svg>");
    el.innerHTML = parts.join("");
    const hit = el.querySelector(".hit");
    hit.addEventListener("mousemove", (e) => {
      const box = hit.getBoundingClientRect();
      const t = t0 + ((e.clientX - box.left) / box.width) * (t1 - t0);
      let best = samples[0];
      for (const s of samples) if (Math.abs(new Date(s.at).getTime() - t) < Math.abs(new Date(best.at).getTime() - t)) best = s;
      showTip(e, fmtTime.format(new Date(best.at)) +
        "\nЗагрузка GPU: " + (best.gpu_util == null ? "—" : Math.round(best.gpu_util) + "%") +
        "\nKV-кэш: " + pct(best.kv_cache) + "\nЗапросов: " + num(best.running) + (best.waiting ? " · ждут " + num(best.waiting) : "") +
        "\nОтвет: " + num(best.gen_tps) + " ток/с · чтение: " + num(best.prompt_tps) + " ток/с" +
        (best.power_w != null ? "\nПитание: " + num(best.power_w) + " Вт" : ""));
    });
    hit.addEventListener("mouseleave", hideTip);
  }

  function renderClinicLoad(items) {
    const total = items.reduce((a, c) => a + c.work_s, 0) || 1;
    table("clinic-load", [["Клиника"], ["Приёмов", "num"], ["Минут записи", "num"], ["Дней с приёмами", "num"], ["Больше всего за час", "num"], ["Доля работы сервера", "num"]],
      items.map((c) => `<tr><td>${esc(c.name)}</td><td class="num">${c.appointments}</td><td class="num">${num(c.audio_min)}</td>
        <td class="num">${c.active_days}</td><td class="num">${c.peak_hour_appts}</td><td class="num">${pct(c.work_s / total)}</td></tr>`),
      "Записей ещё нет");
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
  document.querySelectorAll(".tab").forEach((t) => t.addEventListener("click", () => {
    showView(t.dataset.view);
    load();
  }));
  let resizeTimer;
  window.addEventListener("resize", () => {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(load, 300);
  });

  showView(view);
  load().then(() => { if (!$("dash").hidden) start(); });
})();
