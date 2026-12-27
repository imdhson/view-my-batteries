(function () {
  "use strict";

  const joinScreen = document.getElementById("join-screen");
  const dashboard = document.getElementById("dashboard");
  const joinForm = document.getElementById("join-form");
  const roomInput = document.getElementById("room-input");
  const nameInput = document.getElementById("name-input");
  const joinError = document.getElementById("join-error");

  const roomLabel = document.getElementById("room-label");
  const connStatus = document.getElementById("conn-status");
  const connStatusText = document.getElementById("conn-status-text");
  const btnCopyId = document.getElementById("btn-copy-id");
  const btnToggleOffline = document.getElementById("btn-toggle-offline");
  const leaveBtn = document.getElementById("leave-btn");
  const srStatus = document.getElementById("sr-status");
  const grid = document.getElementById("device-grid");

  const renameDialog = document.getElementById("rename-dialog");
  const renameForm = document.getElementById("rename-form");
  const renameInput = document.getElementById("rename-input");
  const renameCancel = document.getElementById("rename-cancel");

  const leaveDialog = document.getElementById("leave-dialog");
  const leaveCancel = document.getElementById("leave-cancel");
  const leaveConfirm = document.getElementById("leave-confirm");

  const ID_RE = /^[A-Za-z0-9_-]{1,64}$/;
  const TOKEN_RE = /^[A-Za-z0-9_-]{16,128}$/;
  const DEVICE_TYPE_LABEL = { desktop: "데스크톱", mobile: "모바일", tablet: "태블릿" };
  const STORAGE_KEYS = {
    deviceId: "vmb_deviceId",
    deviceToken: "vmb_deviceToken",
    roomId: "vmb_roomId",
    deviceName: "vmb_deviceName",
    hideOffline: "vmb_hideOffline"
  };

  function generateUuid() {
    if (window.crypto && crypto.randomUUID) return crypto.randomUUID();
    return "dev-" + Math.random().toString(36).slice(2) + Date.now().toString(36);
  }

  function generateToken() {
    if (window.crypto && crypto.getRandomValues) {
      const bytes = new Uint8Array(32);
      crypto.getRandomValues(bytes);
      let hex = "";
      for (let i = 0; i < bytes.length; i++) {
        hex += bytes[i].toString(16).padStart(2, "0");
      }
      return hex;
    }
    return (Math.random().toString(36).slice(2) + Math.random().toString(36).slice(2) + Date.now().toString(36)).slice(0, 48);
  }

  function readStorage(key) {
    try {
      return localStorage.getItem(key) || "";
    } catch (e) {
      return "";
    }
  }

  function writeStorage(key, value) {
    try {
      localStorage.setItem(key, value);
    } catch (e) {
      // Ignore storage quota / private mode errors.
    }
  }

  function removeStorage(key) {
    try {
      localStorage.removeItem(key);
    } catch (e) {
      // Ignore storage errors.
    }
  }

  function getOrCreateDeviceId() {
    let id = readStorage(STORAGE_KEYS.deviceId);
    if (!ID_RE.test(id)) {
      id = generateUuid();
      writeStorage(STORAGE_KEYS.deviceId, id);
    }
    return id;
  }

  function getOrCreateDeviceToken() {
    let token = readStorage(STORAGE_KEYS.deviceToken);
    if (!TOKEN_RE.test(token)) {
      token = generateToken();
      writeStorage(STORAGE_KEYS.deviceToken, token);
    }
    return token;
  }

  let deviceId = getOrCreateDeviceId();
  let deviceToken = getOrCreateDeviceToken();
  let myPublicId = "";
  let authRetried = false;

  let roomId = readStorage(STORAGE_KEYS.roomId);
  let deviceName = readStorage(STORAGE_KEYS.deviceName);
  let hideOffline = readStorage(STORAGE_KEYS.hideOffline) === "1";

  let eventSource = null;
  let batteryManager = null;
  let heartbeatTimer = null;
  let tickTimer = null;
  let copyResetTimer = null;

  let lastLevel = null;
  let lastCharging = null;
  let lastChargingTime = null;
  let lastDischargingTime = null;
  let batterySupported = false;

  let clockOffset = 0;
  let lastDevices = null;
  let cachedBatteryRows = [];
  const levelTracker = Object.create(null);

  // High-entropy platform version (Chromium only) for accurate Windows 11 / OS labeling.
  let uaHints = null;
  let cachedUA = null;

  if (navigator.userAgentData && navigator.userAgentData.getHighEntropyValues) {
    navigator.userAgentData.getHighEntropyValues(["platformVersion"]).then(function (h) {
      uaHints = h;
      cachedUA = null;
      if (roomId) sendUpdate();
    }).catch(function () {
      // Optional hint unavailable.
    });
  }

  function parseUA() {
    if (cachedUA) return cachedUA;

    const ua = navigator.userAgent || "";
    const touch = navigator.maxTouchPoints || 0;
    let m;
    let platform = "기기";
    let os = "";
    let osVersion = "";
    let deviceType = "desktop";

    if (/iPhone/.test(ua)) {
      platform = "iPhone"; os = "iOS"; deviceType = "mobile";
    } else if (/iPad/.test(ua) || (/Macintosh/.test(ua) && touch > 1)) {
      platform = "iPad"; os = "iPadOS"; deviceType = "tablet";
    } else if (/Android/.test(ua)) {
      platform = "Android"; os = "Android";
      deviceType = /Mobile/.test(ua) ? "mobile" : "tablet";
      if ((m = ua.match(/Android (\d+(?:\.\d+)?)/))) osVersion = m[1];
    } else if (/Macintosh/.test(ua)) {
      platform = "Mac"; os = "macOS";
    } else if (/Windows/.test(ua)) {
      platform = "Windows PC"; os = "Windows";
    } else if (/CrOS/.test(ua)) {
      platform = "Chromebook"; os = "ChromeOS";
    } else if (/Linux/.test(ua)) {
      platform = "Linux"; os = "Linux";
    }

    if ((os === "iOS" || os === "iPadOS") && (m = ua.match(/OS (\d+)_(\d+)/))) {
      osVersion = m[1] + "." + m[2];
    }
    if (uaHints && uaHints.platformVersion) {
      const major = parseInt(uaHints.platformVersion, 10);
      if (os === "Windows") osVersion = major >= 13 ? "11" : (major > 0 ? "10" : "");
      else if (os === "macOS" || os === "Android") osVersion = uaHints.platformVersion.replace(/(\.0)+$/, "");
    }
    if (navigator.userAgentData && navigator.userAgentData.mobile) {
      deviceType = "mobile";
    }

    let browser = "";
    if ((m = ua.match(/Edg\/(\d+)/))) browser = "Edge " + m[1];
    else if ((m = ua.match(/SamsungBrowser\/(\d+)/))) browser = "Samsung Internet " + m[1];
    else if ((m = ua.match(/(?:Chrome|CriOS)\/(\d+)/))) browser = "Chrome " + m[1];
    else if ((m = ua.match(/(?:Firefox|FxiOS)\/(\d+)/))) browser = "Firefox " + m[1];
    else if (/Safari\//.test(ua)) browser = "Safari" + ((m = ua.match(/Version\/(\d+(?:\.\d+)?)/)) ? " " + m[1] : "");

    cachedUA = { platform: platform, os: os, osVersion: osVersion, deviceType: deviceType, browser: browser };
    return cachedUA;
  }

  function guessDeviceName() {
    const p = parseUA();
    const browser = p.browser.replace(/ [\d.]+$/, "");
    return browser ? p.platform + " · " + browser : p.platform;
  }

  // Only minimal non-fingerprinting device info is collected and shared.
  function collectMinimalInfo() {
    const p = parseUA();
    return {
      os: p.os,
      osVersion: p.osVersion,
      browser: p.browser,
      deviceType: p.deviceType
    };
  }

  function announce(message) {
    srStatus.textContent = "";
    setTimeout(function () {
      srStatus.textContent = message;
    }, 10);
  }

  function setConnState(state) {
    connStatus.classList.remove("is-live", "is-offline");
    if (state === "live") {
      connStatus.classList.add("is-live");
      connStatusText.textContent = "실시간 연결됨";
    } else if (state === "offline") {
      connStatus.classList.add("is-offline");
      connStatusText.textContent = "오프라인";
    } else {
      connStatusText.textContent = "연결 중";
    }
  }

  function secondsSince(iso) {
    return Math.max(0, (Date.now() + clockOffset - new Date(iso).getTime()) / 1000);
  }

  function formatDuration(sec) {
    sec = Math.floor(sec);
    if (sec < 60) return sec + "초";
    const min = Math.floor(sec / 60);
    if (min < 60) return min + "분";
    const hr = Math.floor(min / 60);
    if (hr < 24) return hr + "시간" + (min % 60 ? " " + (min % 60) + "분" : "");
    return Math.floor(hr / 24) + "일";
  }

  function formatAgo(iso) {
    const diff = secondsSince(iso);
    if (diff < 5) return "방금 전";
    return formatDuration(diff) + " 전";
  }

  function sendUpdate() {
    if (!roomId) return;
    const cTime = lastChargingTime === Infinity ? -1 : lastChargingTime;
    const dTime = lastDischargingTime === Infinity ? -1 : lastDischargingTime;
    const body = {
      roomId: roomId,
      deviceId: deviceId,
      deviceToken: deviceToken,
      name: deviceName || guessDeviceName(),
      supported: batterySupported,
      level: batterySupported ? lastLevel : null,
      charging: batterySupported ? lastCharging : null,
      chargingTime: batterySupported ? cTime : null,
      dischargingTime: batterySupported ? dTime : null,
      info: collectMinimalInfo()
    };

    fetch("/api/battery", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    }).then(function (res) {
      if (res.status === 403 && !authRetried) {
        authRetried = true;
        deviceId = generateUuid();
        deviceToken = generateToken();
        writeStorage(STORAGE_KEYS.deviceId, deviceId);
        writeStorage(STORAGE_KEYS.deviceToken, deviceToken);
        myPublicId = "";
        connectStream();
        sendUpdate();
        return null;
      }
      if (!res.ok) return null;
      return res.json();
    }).then(function (data) {
      if (!data || !data.publicId) return;
      authRetried = false;
      const changed = myPublicId !== data.publicId;
      myPublicId = data.publicId;
      if (changed && lastDevices) {
        render(lastDevices);
      }
    }).catch(function (e) {
      console.warn("Failed to update battery status:", e);
    });
  }

  function onBatteryChange() {
    if (!batteryManager) return;
    lastLevel = batteryManager.level;
    lastCharging = batteryManager.charging;
    lastChargingTime = batteryManager.chargingTime;
    lastDischargingTime = batteryManager.dischargingTime;
    sendUpdate();
  }

  function initBattery() {
    if (batteryManager) {
      lastLevel = batteryManager.level;
      lastCharging = batteryManager.charging;
      lastChargingTime = batteryManager.chargingTime;
      lastDischargingTime = batteryManager.dischargingTime;
      sendUpdate();
      return;
    }

    if (navigator.getBattery) {
      navigator.getBattery().then(function (bm) {
        batteryManager = bm;
        batterySupported = true;
        lastLevel = bm.level;
        lastCharging = bm.charging;
        lastChargingTime = bm.chargingTime;
        lastDischargingTime = bm.dischargingTime;
        bm.addEventListener("levelchange", onBatteryChange);
        bm.addEventListener("chargingchange", onBatteryChange);
        bm.addEventListener("chargingtimechange", onBatteryChange);
        bm.addEventListener("dischargingtimechange", onBatteryChange);
        sendUpdate();
      }).catch(function () {
        batterySupported = false;
        sendUpdate();
      });
    } else {
      batterySupported = false;
      sendUpdate();
    }
  }

  function leaveRoom() {
    if (!roomId) return;
    const payload = JSON.stringify({
      roomId: roomId,
      deviceId: deviceId,
      deviceToken: deviceToken
    });
    fetch("/api/leave", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: payload,
      keepalive: true
    }).catch(function (e) {
      console.warn("Failed to send leave request:", e);
    });
  }

  function computeSimulatedPercent(tr, now) {
    const baseLevel = tr.level;
    let fakeDecimals = 0;

    // Keep exact values at 0% and 100%.
    if (baseLevel < 1.0 && baseLevel > 0.0) {
      const elapsed = Math.max(0, (now - (tr.changedAt || now)) / 1000);
      if (tr.charging) {
        fakeDecimals = 0.99 * (1 - Math.exp(-0.005 * elapsed));
      } else {
        fakeDecimals = 0.99 * Math.exp(-0.001 * elapsed);
      }
    }

    let val = Math.round(baseLevel * 100) + fakeDecimals;
    if (val >= 100) val = 100;
    if (val < 0) val = 0;
    return val;
  }

  function formatLevelParts(baseLevel, val) {
    if (baseLevel <= 0 || baseLevel >= 1) {
      const exact = String(Math.round(baseLevel * 100));
      return { intText: exact, decText: "%", full: exact + "%" };
    }
    const fixed = val.toFixed(2);
    const dot = fixed.indexOf(".");
    return {
      intText: fixed.slice(0, dot),
      decText: fixed.slice(dot) + "%",
      full: fixed + "%"
    };
  }

  function levelTier(pct) {
    if (pct <= 20) return "low";
    if (pct <= 50) return "medium";
    return "healthy";
  }

  function updateOfflineToggleUI(offlineCount) {
    btnToggleOffline.setAttribute("aria-pressed", hideOffline ? "true" : "false");
    const base = hideOffline ? "오프라인 표시" : "오프라인 숨기기";
    btnToggleOffline.textContent = offlineCount > 0 ? base + " (" + offlineCount + ")" : base;
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function renderEmptyState(message, actionLabel, onAction) {
    const box = el("div", "empty-state");
    box.setAttribute("role", "status");
    box.appendChild(el("p", "", message));
    if (actionLabel && onAction) {
      const btn = el("button", "btn btn--sm", actionLabel);
      btn.type = "button";
      btn.addEventListener("click", onAction);
      box.appendChild(btn);
    }
    grid.replaceChildren(box);
  }

  function render(devices) {
    lastDevices = Array.isArray(devices) ? devices : [];
    const offlineCount = lastDevices.reduce(function (acc, d) {
      return acc + (d.online ? 0 : 1);
    }, 0);
    updateOfflineToggleUI(offlineCount);

    const anyModalOpen = renameDialog.open || leaveDialog.open;
    const shouldRestoreRenameFocus = !anyModalOpen &&
      document.activeElement &&
      document.activeElement.getAttribute("data-action") === "rename";

    cachedBatteryRows = [];

    if (lastDevices.length === 0) {
      renderEmptyState("연결된 기기가 없습니다. 다른 기기에서 같은 ID로 입장해보세요.");
      return;
    }

    const visibleDevices = hideOffline
      ? lastDevices.filter(function (d) { return d.online; })
      : lastDevices;

    if (visibleDevices.length === 0) {
      renderEmptyState(
        "모든 기기가 오프라인 상태입니다.",
        "오프라인 기기 보기",
        function () {
          hideOffline = false;
          writeStorage(STORAGE_KEYS.hideOffline, "0");
          render(lastDevices);
          announce("오프라인 기기를 표시합니다.");
        }
      );
      return;
    }

    const now = Date.now();
    const frag = document.createDocumentFragment();
    let renameBtnToFocus = null;

    for (let i = 0; i < visibleDevices.length; i++) {
      const d = visibleDevices[i];
      const isMe = Boolean(myPublicId && d.id === myPublicId);
      const hasBattery = Boolean(d.supported && d.level !== null && d.level !== undefined);
      const pct = hasBattery ? Math.round(d.level * 100) : 0;
      const isLow = hasBattery && pct <= 20 && !d.charging;

      if (hasBattery) {
        const tr = levelTracker[d.id] || {};
        if (tr.level !== d.level || tr.charging !== d.charging) {
          tr.level = d.level;
          tr.charging = d.charging;
          tr.changedAt = now;
        }
        tr.lastFull = "";
        levelTracker[d.id] = tr;
      }

      const cardClasses = ["device-card"];
      if (isMe) cardClasses.push("device-card--me");
      if (!d.online) cardClasses.push("device-card--offline");
      if (isLow) cardClasses.push("device-card--low");

      const card = el("article", cardClasses.join(" "));

      // Header
      const headGroup = el("div", "device-head-group");
      const head = el("div", "device-head");
      const titleWrap = el("div", "device-title-wrap");
      const nameRow = el("div", "device-name-row");
      const nameEl = el("h2", "device-name", d.name || "Unknown device");
      nameEl.title = d.name || "Unknown device";
      nameRow.appendChild(nameEl);

      if (isMe) nameRow.appendChild(el("span", "badge badge--me", "이 기기"));
      if (isLow) nameRow.appendChild(el("span", "badge badge--low", "배터리 부족"));

      titleWrap.appendChild(nameRow);
      head.appendChild(titleWrap);

      if (isMe) {
        const renameBtn = el("button", "btn btn--inline", "이름 변경");
        renameBtn.type = "button";
        renameBtn.setAttribute("data-action", "rename");
        renameBtn.addEventListener("click", openRenameDialog);
        head.appendChild(renameBtn);
        renameBtnToFocus = renameBtn;
      }

      headGroup.appendChild(head);

      const info = d.info || {};
      const osPart = [info.os, info.osVersion].filter(Boolean).join(" ");
      const typePart = DEVICE_TYPE_LABEL[info.deviceType] || "";
      const summary = [osPart, info.browser, typePart].filter(Boolean).join(" · ");
      if (summary) {
        headGroup.appendChild(el("div", "device-meta", summary));
      }

      card.appendChild(headGroup);

      // Presence
      const presenceRow = el("div", "presence-row");
      const pill = el("span", d.online ? "presence-pill presence-pill--online" : "presence-pill");
      pill.appendChild(el("span", "status-dot"));
      pill.lastChild.setAttribute("aria-hidden", "true");
      pill.appendChild(document.createTextNode(d.online ? "실시간 연결됨" : "오프라인"));
      presenceRow.appendChild(pill);

      if (d.online && d.connectedAt) {
        const sub = el("span", "presence-sub");
        sub.appendChild(document.createTextNode("접속 "));
        const durSpan = el("span", "", formatDuration(secondsSince(d.connectedAt)));
        durSpan.setAttribute("data-time-connected", d.connectedAt);
        sub.appendChild(durSpan);
        sub.appendChild(document.createTextNode("째"));
        presenceRow.appendChild(sub);
      } else {
        const timeStr = d.lastSeen || d.updatedAt;
        if (timeStr) {
          const sub = el("span", "presence-sub");
          sub.appendChild(document.createTextNode("마지막 접속 "));
          const agoSpan = el("span", "", formatAgo(timeStr));
          agoSpan.setAttribute("data-time-ago", timeStr);
          sub.appendChild(agoSpan);
          presenceRow.appendChild(sub);
        }
      }

      card.appendChild(presenceRow);

      // Battery block
      if (hasBattery) {
        const tier = levelTier(pct);
        const batteryBlock = el("div", "battery-block");
        const levelRow = el("div", "level-row");

        const readout = el("div", "level-readout level-" + tier);
        readout.setAttribute("aria-hidden", "true");
        const intEl = el("span", "level-int");
        const decEl = el("span", "level-dec");
        readout.appendChild(intEl);
        readout.appendChild(decEl);

        const track = el("div", "bar-track");
        track.setAttribute("role", "progressbar");
        track.setAttribute("aria-label", (d.name || "기기") + " 배터리 잔량");
        track.setAttribute("aria-valuemin", "0");
        track.setAttribute("aria-valuemax", "100");
        track.setAttribute("aria-valuenow", String(pct));

        const fill = el("div", "bar-fill bar-fill--" + tier);
        track.appendChild(fill);

        levelRow.appendChild(readout);
        levelRow.appendChild(track);
        batteryBlock.appendChild(levelRow);

        const tr = levelTracker[d.id];
        const simVal = computeSimulatedPercent(tr, now);
        const parts = formatLevelParts(tr.level, simVal);
        intEl.textContent = parts.intText;
        decEl.textContent = parts.decText;
        fill.style.width = simVal.toFixed(2) + "%";
        track.setAttribute("aria-valuenow", String(pct));
        tr.lastFull = parts.full;

        cachedBatteryRows.push({
          id: d.id,
          intEl: intEl,
          decEl: decEl,
          fillEl: fill
        });

        let timeText = "";
        if (d.charging) {
          if (d.chargingTime === 0 || d.level === 1) timeText = "충전 완료됨";
          else if (d.chargingTime === -1) timeText = "예상 시간 계산 중";
          else if (d.chargingTime != null) timeText = "완충까지 약 " + formatDuration(d.chargingTime);
        } else {
          if (d.dischargingTime === -1) timeText = "예상 시간 계산 중";
          else if (d.dischargingTime != null) timeText = "방전까지 약 " + formatDuration(d.dischargingTime);
        }

        if (d.charging || timeText) {
          const subRow = el("div", "battery-sub");
          subRow.appendChild(d.charging ? el("span", "charge-label", "충전 중") : el("span", "", ""));
          if (timeText) subRow.appendChild(el("span", "", timeText));
          batteryBlock.appendChild(subRow);
        }

        card.appendChild(batteryBlock);
      } else {
        card.appendChild(
          el("div", "unsupported-box", "배터리 정보 없음 — 배터리가 없거나 브라우저에서 지원하지 않습니다.")
        );
      }

      // Footer timestamp
      if (d.updatedAt) {
        const foot = el("div", "device-foot");
        const updatedSpan = el("span");
        const agoEl = el("span", "", formatAgo(d.updatedAt));
        agoEl.setAttribute("data-time-ago", d.updatedAt);
        updatedSpan.appendChild(agoEl);
        updatedSpan.appendChild(document.createTextNode(" 업데이트"));
        foot.appendChild(updatedSpan);
        card.appendChild(foot);
      }

      frag.appendChild(card);
    }

    grid.replaceChildren(frag);

    if (shouldRestoreRenameFocus && renameBtnToFocus) {
      renameBtnToFocus.focus({ preventScroll: true });
    }
  }

  // Lightweight 1-second timer for subtle simulated decimals and relative timestamps.
  function runTick() {
    if (dashboard.hidden || document.visibilityState !== "visible") return;

    const now = Date.now();
    for (let i = 0; i < cachedBatteryRows.length; i++) {
      const row = cachedBatteryRows[i];
      const tr = levelTracker[row.id];
      if (!tr || tr.level <= 0 || tr.level >= 1) continue;

      const simVal = computeSimulatedPercent(tr, now);
      const parts = formatLevelParts(tr.level, simVal);
      if (tr.lastFull !== parts.full) {
        tr.lastFull = parts.full;
        row.intEl.textContent = parts.intText;
        row.decEl.textContent = parts.decText;
        row.fillEl.style.width = simVal.toFixed(2) + "%";
      }
    }

    const timeAgoEls = grid.querySelectorAll("[data-time-ago]");
    for (let i = 0; i < timeAgoEls.length; i++) {
      const node = timeAgoEls[i];
      const next = formatAgo(node.getAttribute("data-time-ago"));
      if (node.textContent !== next) node.textContent = next;
    }

    const timeConnEls = grid.querySelectorAll("[data-time-connected]");
    for (let i = 0; i < timeConnEls.length; i++) {
      const node = timeConnEls[i];
      const next = formatDuration(secondsSince(node.getAttribute("data-time-connected")));
      if (node.textContent !== next) node.textContent = next;
    }
  }

  function connectStream() {
    if (eventSource) {
      eventSource.close();
      eventSource = null;
    }
    if (!roomId) return;

    setConnState("connecting");
    eventSource = new EventSource(
      "/api/stream?roomId=" + encodeURIComponent(roomId) +
      "&deviceId=" + encodeURIComponent(deviceId)
    );
    eventSource.onopen = function () {
      setConnState("live");
    };
    eventSource.onerror = function () {
      setConnState("offline");
    };
    eventSource.onmessage = function (evt) {
      try {
        const snap = JSON.parse(evt.data);
        if (snap.serverTime) {
          clockOffset = new Date(snap.serverTime).getTime() - Date.now();
        }
        render(snap.devices);
      } catch (e) {
        console.error("Failed to parse stream snapshot:", e);
      }
    };
  }

  function startTimers() {
    stopTimers();
    heartbeatTimer = setInterval(function () {
      if (batterySupported && batteryManager) {
        lastLevel = batteryManager.level;
        lastCharging = batteryManager.charging;
        lastChargingTime = batteryManager.chargingTime;
        lastDischargingTime = batteryManager.dischargingTime;
      }
      sendUpdate();
    }, 10000);
    tickTimer = setInterval(runTick, 1000);
  }

  function stopTimers() {
    if (heartbeatTimer) {
      clearInterval(heartbeatTimer);
      heartbeatTimer = null;
    }
    if (tickTimer) {
      clearInterval(tickTimer);
      tickTimer = null;
    }
  }

  function showDashboard() {
    joinScreen.hidden = true;
    dashboard.hidden = false;
    roomLabel.textContent = roomId;
    roomLabel.title = roomId;
    document.title = roomId + " · 내 배터리 보기";
    updateOfflineToggleUI(0);
    renderEmptyState("기기 정보를 불러오는 중입니다...");

    connectStream();
    initBattery();
    startTimers();
  }

  function showJoinError(message) {
    roomInput.setAttribute("aria-invalid", "true");
    joinError.textContent = message;
    joinError.hidden = false;
    roomInput.focus();
  }

  function clearJoinError() {
    roomInput.removeAttribute("aria-invalid");
    joinError.textContent = "";
    joinError.hidden = true;
  }

  function tryJoin(rawId, rawName) {
    const id = (rawId || "").trim();
    if (!ID_RE.test(id)) {
      showJoinError("ID는 영문, 숫자, 하이픈(-), 밑줄(_) 조합 1~64자로 입력해 주세요.");
      return;
    }
    clearJoinError();
    roomId = id;
    deviceName = (rawName || "").trim();
    myPublicId = "";
    authRetried = false;
    writeStorage(STORAGE_KEYS.roomId, roomId);
    writeStorage(STORAGE_KEYS.deviceName, deviceName);
    showDashboard();
  }

  function openRenameDialog() {
    renameInput.value = deviceName;
    renameDialog.showModal();
    renameInput.focus();
    renameInput.select();
  }

  function bindDialogLightDismiss(dialog) {
    dialog.addEventListener("click", function (e) {
      if (e.target === dialog) {
        dialog.close();
      }
    });
  }

  bindDialogLightDismiss(renameDialog);
  bindDialogLightDismiss(leaveDialog);

  renameCancel.addEventListener("click", function () {
    renameDialog.close();
  });

  renameForm.addEventListener("submit", function (e) {
    e.preventDefault();
    deviceName = renameInput.value.trim();
    writeStorage(STORAGE_KEYS.deviceName, deviceName);
    nameInput.value = deviceName;
    renameDialog.close();
    sendUpdate();
    announce(deviceName ? "기기 이름을 변경했습니다." : "기본 기기 이름으로 되돌렸습니다.");
  });

  leaveBtn.addEventListener("click", function () {
    leaveDialog.showModal();
    leaveCancel.focus();
  });

  leaveCancel.addEventListener("click", function () {
    leaveDialog.close();
  });

  leaveConfirm.addEventListener("click", function () {
    leaveDialog.close();
    leaveRoom();
    stopTimers();
    if (eventSource) {
      eventSource.close();
      eventSource = null;
    }
    removeStorage(STORAGE_KEYS.roomId);
    roomId = "";
    myPublicId = "";
    lastDevices = null;
    cachedBatteryRows = [];
    document.title = "내 배터리 보기 · cciicc battery";
    dashboard.hidden = true;
    joinScreen.hidden = false;
    roomInput.value = "";
    clearJoinError();
    roomInput.focus();
  });

  btnCopyId.addEventListener("click", function () {
    if (!roomId || !navigator.clipboard) return;
    navigator.clipboard.writeText(roomId).then(function () {
      btnCopyId.textContent = "복사됨";
      announce("방 ID가 클립보드에 복사되었습니다.");
      if (copyResetTimer) clearTimeout(copyResetTimer);
      copyResetTimer = setTimeout(function () {
        btnCopyId.textContent = "ID 복사";
      }, 2000);
    }).catch(function () {
      announce("ID 복사에 실패했습니다.");
    });
  });

  btnToggleOffline.addEventListener("click", function () {
    hideOffline = !hideOffline;
    writeStorage(STORAGE_KEYS.hideOffline, hideOffline ? "1" : "0");
    if (lastDevices) {
      render(lastDevices);
    } else {
      updateOfflineToggleUI(0);
    }
    announce(hideOffline ? "오프라인 기기를 숨깁니다." : "오프라인 기기를 표시합니다.");
  });

  roomInput.addEventListener("input", clearJoinError);

  joinForm.addEventListener("submit", function (e) {
    e.preventDefault();
    tryJoin(roomInput.value, nameInput.value);
  });

  document.addEventListener("visibilitychange", function () {
    if (document.visibilityState === "visible" && roomId) {
      runTick();
    }
  });

  window.addEventListener("online", function () {
    if (roomId) sendUpdate();
  });

  if (deviceName) nameInput.value = deviceName;

  if (roomId && ID_RE.test(roomId)) {
    showDashboard();
  } else {
    removeStorage(STORAGE_KEYS.roomId);
    roomId = "";
    joinScreen.hidden = false;
    dashboard.hidden = true;
    roomInput.focus();
  }
})();
