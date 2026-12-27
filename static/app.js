(function () {
  "use strict";

  const joinScreen = document.getElementById("join-screen");
  const dashboard = document.getElementById("dashboard");
  const joinForm = document.getElementById("join-form");
  const roomInput = document.getElementById("room-input");
  const nameInput = document.getElementById("name-input");
  const joinError = document.getElementById("join-error");

  const roomLabel = document.getElementById("room-label");
  const wakeLockStatus = document.getElementById("wakelock-status");
  const wakeLockStatusText = document.getElementById("wakelock-status-text");
  const connStatus = document.getElementById("conn-status");
  const connStatusText = document.getElementById("conn-status-text");
  const btnInstall = document.getElementById("btn-install");
  const btnInstallJoin = document.getElementById("btn-install-join");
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
  let batterySupported = false;

  let clockOffset = 0;
  let lastDevices = null;
  let cachedBatteryRows = [];

  let wakeLockSentinel = null;
  let wakeLockPending = false;
  let deferredInstallPrompt = null;

  // Constants mirroring server-side estimator.go for bit-exact live updates.
  const CC_CV_KNEE = 80.0;
  const CC_CV_K = 3.0;
  const SOFT_CAP_KNEE = 0.90;
  const SOFT_CAP_HEADROOM = 0.09;
  const MAX_DISPLAY_REMAINING_SEC = 99 * 24 * 3600;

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
    sec = Math.max(0, Math.floor(sec));
    if (sec < 60) return sec + "초";
    const min = Math.floor(sec / 60);
    if (min < 60) return min + "분";
    const hr = Math.floor(min / 60);
    if (hr < 24) return hr + "시간" + (min % 60 ? " " + (min % 60) + "분" : "");
    const days = Math.floor(hr / 24);
    const remHr = hr % 24;
    return days + "일" + (remHr ? " " + remHr + "시간" : "");
  }

  function formatRemainingDuration(sec) {
    if (!Number.isFinite(sec) || sec < 0) return "";
    if (sec >= MAX_DISPLAY_REMAINING_SEC) return "99일 이상";
    if (sec < 60) return Math.max(1, Math.round(sec)) + "초";
    return formatDuration(sec);
  }

  function formatRatePerHour(ratePerHour) {
    if (!Number.isFinite(ratePerHour)) return "";
    const sign = ratePerHour >= 0 ? "+" : "-";
    const abs = Math.abs(ratePerHour);
    if (abs < 0.05) return sign + "<0.1%/h";
    if (abs >= 100) return sign + Math.round(abs) + "%/h";
    return sign + abs.toFixed(1) + "%/h";
  }

  function formatAgo(iso) {
    const diff = secondsSince(iso);
    if (diff < 5) return "방금 전";
    return formatDuration(diff) + " 전";
  }

  function sendUpdate() {
    if (!roomId) return;
    const body = {
      roomId: roomId,
      deviceId: deviceId,
      deviceToken: deviceToken,
      name: deviceName || guessDeviceName(),
      supported: batterySupported,
      level: batterySupported ? lastLevel : null,
      charging: batterySupported ? lastCharging : null,
      chargingTime: null,
      dischargingTime: null,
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
    sendUpdate();
  }

  function initBattery() {
    if (batteryManager) {
      lastLevel = batteryManager.level;
      lastCharging = batteryManager.charging;
      sendUpdate();
      return;
    }

    if (navigator.getBattery) {
      navigator.getBattery().then(function (bm) {
        batteryManager = bm;
        batterySupported = true;
        lastLevel = bm.level;
        lastCharging = bm.charging;
        bm.addEventListener("levelchange", onBatteryChange);
        bm.addEventListener("chargingchange", onBatteryChange);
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

  function ccCvMultiplier(pct) {
    if (pct <= CC_CV_KNEE) return 1.0;
    const clamped = Math.min(100.0, pct);
    const x = (clamped - CC_CV_KNEE) / (100.0 - CC_CV_KNEE);
    return 1.0 + CC_CV_K * x * x;
  }

  function ccCvAntiderivative(pct) {
    if (pct <= 0) return 0;
    const clamped = Math.min(100.0, pct);
    if (clamped <= CC_CV_KNEE) return clamped;
    const d = clamped - CC_CV_KNEE;
    const span = 100.0 - CC_CV_KNEE;
    return clamped + CC_CV_K * (span / 3.0) * Math.pow(d / span, 3);
  }

  function ccCvBucketUnits(pct) {
    if (pct >= 100) return ccCvMultiplier(100);
    const lo = Math.max(0, pct);
    const hi = Math.min(100, lo + 1.0);
    const span = hi - lo;
    if (span <= 1e-6) return ccCvMultiplier(lo);
    return (ccCvAntiderivative(hi) - ccCvAntiderivative(lo)) / span;
  }

  function ccCvIntegral(fromPct, toPct) {
    if (toPct <= fromPct) return 0;
    return Math.max(0, ccCvAntiderivative(toPct) - ccCvAntiderivative(fromPct));
  }

  function softProgress(u) {
    if (u <= 0) return 0;
    if (u <= SOFT_CAP_KNEE) return u;
    return SOFT_CAP_KNEE + SOFT_CAP_HEADROOM * (1 - Math.exp(-(u - SOFT_CAP_KNEE) / SOFT_CAP_HEADROOM));
  }

  function splitFixedPercent(val) {
    const fixed = val.toFixed(2);
    const dot = fixed.indexOf(".");
    return {
      intText: fixed.slice(0, dot),
      decText: fixed.slice(dot) + "%",
      full: fixed + "%"
    };
  }

  function exactIntegerPercent(intVal) {
    const text = String(intVal);
    return { intText: text, decText: "%", full: text + "%" };
  }

  function evaluateBatteryDisplay(d, evalMs) {
    const rawPct = Math.max(0, Math.min(100, d.level * 100));
    const roundedInt = Math.round(rawPct);
    const est = d.estimate || null;

    if ((est && est.stage === "full") || (d.charging && rawPct >= 99.999)) {
      const p = exactIntegerPercent(100);
      return {
        intText: p.intText,
        decText: p.decText,
        fullText: p.full,
        barPct: 100,
        ariaVal: 100,
        chargeText: "충전 중",
        chargeWarn: false,
        timeText: "충전 완료됨",
        rateText: "",
        rateClass: "",
        confText: "",
        confTier: ""
      };
    }

    if ((est && est.stage === "empty") || (!d.charging && rawPct <= 0.001)) {
      const p = exactIntegerPercent(0);
      return {
        intText: p.intText,
        decText: p.decText,
        fullText: p.full,
        barPct: 0,
        ariaVal: 0,
        chargeText: "",
        chargeWarn: false,
        timeText: "배터리 방전됨",
        rateText: "",
        rateClass: "",
        confText: "",
        confTier: ""
      };
    }

    if (!est || !est.ready || !(est.basePaceSec > 0)) {
      const p = (est && est.nativePrecision) ? splitFixedPercent(rawPct) : exactIntegerPercent(roundedInt);
      const transitions = est ? Math.min(Math.max(est.transitions || 0, 0), 2) : 0;
      return {
        intText: p.intText,
        decText: p.decText,
        fullText: p.full,
        barPct: (est && est.nativePrecision) ? rawPct : roundedInt,
        ariaVal: roundedInt,
        chargeText: d.charging ? "충전 중" : "",
        chargeWarn: false,
        timeText: "속도 측정 중 (" + transitions + "/2)",
        rateText: "",
        rateClass: "",
        confText: "",
        confTier: ""
      };
    }

    const dir = est.direction >= 0 ? 1 : -1;
    const anchorPct = Number.isFinite(est.anchorLevel) ? est.anchorLevel : rawPct;
    const baseInt = Math.round(anchorPct);
    const localMult = dir > 0 ? ccCvBucketUnits(Math.floor(anchorPct)) : 1.0;
    const basePace = est.basePaceSec;
    const localPace = est.localPaceSec > 0 ? est.localPaceSec : (basePace * localMult);
    const hasAnchor = Boolean(est.hasAnchor && est.anchorTime);
    const anchorMs = hasAnchor ? new Date(est.anchorTime).getTime() : evalMs;
    const elapsed = hasAnchor && Number.isFinite(anchorMs) ? Math.max(0, (evalMs - anchorMs) / 1000) : 0;

    let simPct = roundedInt;
    let parts;
    if (est.nativePrecision) {
      simPct = rawPct;
      parts = splitFixedPercent(simPct);
    } else if (!hasAnchor) {
      simPct = roundedInt;
      parts = exactIntegerPercent(roundedInt);
    } else {
      const u = localPace > 0 ? elapsed / localPace : 0;
      const prog = softProgress(u);
      if (dir > 0) {
        simPct = Math.min(99.99, Math.max(0, baseInt + prog));
      } else {
        simPct = Math.max(0.01, Math.min(99.99, baseInt + (0.99 - prog)));
      }
      parts = splitFixedPercent(simPct);
    }

    // Online right-censored lag correction: when elapsed exceeds expected bucket
    // duration, smoothly blend elapsed into effective base pace in real time.
    let basePaceEff = basePace;
    const lagRatio = (hasAnchor && localPace > 0) ? (elapsed / localPace) : 0;
    if (hasAnchor && elapsed > localPace) {
      const w = est.effectiveWeight > 0 ? est.effectiveWeight : 1.0;
      basePaceEff = (w * basePace + (elapsed / localMult)) / (w + 1);
    }

    const localPaceEff = basePaceEff * localMult;
    const ratePerHour = localPaceEff > 0 ? (3600 / localPaceEff) * dir : 0;
    const remSec = dir > 0
      ? basePaceEff * ccCvIntegral(simPct, 100)
      : basePaceEff * simPct;

    let chargeText = "";
    let chargeWarn = false;
    if (est.netDrainWhileCharging) {
      chargeText = "충전 중 소모";
      chargeWarn = true;
    } else if (d.charging) {
      chargeText = "충전 중";
    }

    const timePrefix = dir > 0 ? "완충까지 약 " : "방전까지 약 ";
    const timeText = timePrefix + formatRemainingDuration(remSec);
    const rateText = formatRatePerHour(ratePerHour);
    const rateClass = est.netDrainWhileCharging
      ? "battery-rate--warn"
      : (dir > 0 ? "battery-rate--charging" : "battery-rate--draining");

    let confText = "초기 추정";
    let confTier = "low";
    if (lagRatio > 2.5) {
      confText = "변동 중";
      confTier = "low";
    } else if (est.confidence === "high") {
      confText = "안정됨";
      confTier = "high";
    } else if (est.confidence === "medium") {
      confText = "보통";
      confTier = "medium";
    } else if ((est.sampleCount || 0) > 1) {
      confText = "변동 큼";
      confTier = "low";
    }

    return {
      intText: parts.intText,
      decText: parts.decText,
      fullText: parts.full,
      barPct: simPct,
      ariaVal: roundedInt,
      chargeText: chargeText,
      chargeWarn: chargeWarn,
      timeText: timeText,
      rateText: rateText,
      rateClass: rateClass,
      confText: confText,
      confTier: confTier
    };
  }

  function updateWakeLockUI(active) {
    if (!wakeLockStatus || !wakeLockStatusText) return;
    if (active) {
      wakeLockStatus.hidden = false;
      wakeLockStatus.classList.add("is-active");
      wakeLockStatusText.textContent = "화면 유지";
    } else {
      wakeLockStatus.classList.remove("is-active");
      wakeLockStatus.hidden = true;
    }
  }

  function requestWakeLock() {
    if (!("wakeLock" in navigator) || !navigator.wakeLock || !navigator.wakeLock.request) {
      return;
    }
    if (document.visibilityState !== "visible" || wakeLockSentinel || wakeLockPending) {
      return;
    }
    wakeLockPending = true;
    navigator.wakeLock.request("screen").then(function (sentinel) {
      wakeLockPending = false;
      if (document.visibilityState !== "visible") {
        sentinel.release().catch(function () {});
        return;
      }
      wakeLockSentinel = sentinel;
      updateWakeLockUI(true);
      sentinel.addEventListener("release", function () {
        if (wakeLockSentinel === sentinel) {
          wakeLockSentinel = null;
          updateWakeLockUI(false);
        }
      });
    }).catch(function () {
      wakeLockPending = false;
      updateWakeLockUI(false);
    });
  }

  function updateInstallButtons() {
    const canInstall = Boolean(deferredInstallPrompt);
    if (btnInstall) btnInstall.hidden = !canInstall;
    if (btnInstallJoin) btnInstallJoin.hidden = !canInstall;
  }

  function triggerInstallPrompt() {
    if (!deferredInstallPrompt) return;
    const promptEvent = deferredInstallPrompt;
    deferredInstallPrompt = null;
    updateInstallButtons();
    promptEvent.prompt().then(function () {
      return promptEvent.userChoice;
    }).catch(function () {
      // User dismissed or prompt failed.
    });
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

    const nowServerMs = Date.now() + clockOffset;
    const frag = document.createDocumentFragment();
    let renameBtnToFocus = null;

    for (let i = 0; i < visibleDevices.length; i++) {
      const d = visibleDevices[i];
      const isMe = Boolean(myPublicId && d.id === myPublicId);
      const hasBattery = Boolean(d.supported && d.level !== null && d.level !== undefined);
      const pct = hasBattery ? Math.round(d.level * 100) : 0;
      const isDraining = !d.charging || Boolean(d.estimate && d.estimate.netDrainWhileCharging);
      const isLow = hasBattery && pct <= 20 && isDraining;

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

        const evalMs = d.online
          ? nowServerMs
          : new Date(d.lastSeen || d.updatedAt || nowServerMs).getTime();
        const disp = evaluateBatteryDisplay(d, evalMs);
        intEl.textContent = disp.intText;
        decEl.textContent = disp.decText;
        fill.style.width = disp.barPct.toFixed(2) + "%";
        track.setAttribute("aria-valuenow", String(disp.ariaVal));
        track.setAttribute("aria-valuetext", disp.fullText);

        let timeEl = null;
        if (disp.chargeText || disp.timeText) {
          const subRow = el("div", "battery-sub");
          if (disp.chargeText) {
            subRow.appendChild(
              el("span", disp.chargeWarn ? "charge-label charge-label--warn" : "charge-label", disp.chargeText)
            );
          } else {
            subRow.appendChild(el("span", "", ""));
          }
          timeEl = el("span", "battery-time", disp.timeText);
          subRow.appendChild(timeEl);
          batteryBlock.appendChild(subRow);
        }

        let rateEl = null;
        let confEl = null;
        if (disp.rateText || disp.confText) {
          const metricsRow = el("div", "battery-metrics");
          rateEl = el("span", "battery-rate " + disp.rateClass, disp.rateText);
          confEl = el("span", "confidence-tag confidence-tag--" + disp.confTier, disp.confText);
          metricsRow.appendChild(rateEl);
          metricsRow.appendChild(confEl);
          batteryBlock.appendChild(metricsRow);
        }

        // Only online devices tick live; offline devices stay frozen at lastSeen.
        if (d.online && d.estimate && d.estimate.ready) {
          cachedBatteryRows.push({
            device: d,
            intEl: intEl,
            decEl: decEl,
            fillEl: fill,
            trackEl: track,
            timeEl: timeEl,
            rateEl: rateEl,
            confEl: confEl,
            lastFull: disp.fullText,
            lastTime: disp.timeText,
            lastRate: disp.rateText,
            lastConf: disp.confText,
            lastConfTier: disp.confTier
          });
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

  // Lightweight 1-second timer for live server-synced interpolation, lag-corrected
  // remaining time, and relative timestamps.
  function runTick() {
    if (dashboard.hidden || document.visibilityState !== "visible") return;

    const nowServerMs = Date.now() + clockOffset;
    for (let i = 0; i < cachedBatteryRows.length; i++) {
      const row = cachedBatteryRows[i];
      const disp = evaluateBatteryDisplay(row.device, nowServerMs);

      if (row.lastFull !== disp.fullText) {
        row.lastFull = disp.fullText;
        row.intEl.textContent = disp.intText;
        row.decEl.textContent = disp.decText;
        row.fillEl.style.width = disp.barPct.toFixed(2) + "%";
        row.trackEl.setAttribute("aria-valuetext", disp.fullText);
      }
      if (row.timeEl && row.lastTime !== disp.timeText) {
        row.lastTime = disp.timeText;
        row.timeEl.textContent = disp.timeText;
      }
      if (row.rateEl && row.lastRate !== disp.rateText) {
        row.lastRate = disp.rateText;
        row.rateEl.textContent = disp.rateText;
      }
      if (row.confEl && (row.lastConf !== disp.confText || row.lastConfTier !== disp.confTier)) {
        row.lastConf = disp.confText;
        row.lastConfTier = disp.confTier;
        row.confEl.textContent = disp.confText;
        row.confEl.className = "confidence-tag confidence-tag--" + disp.confTier;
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
    requestWakeLock();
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
    if (document.visibilityState === "visible") {
      requestWakeLock();
      if (roomId) runTick();
    }
  });

  function onUserGestureForWakeLock() {
    if (!wakeLockSentinel && document.visibilityState === "visible") {
      requestWakeLock();
    }
  }
  window.addEventListener("pointerdown", onUserGestureForWakeLock, { passive: true });
  window.addEventListener("keydown", onUserGestureForWakeLock, { passive: true });

  window.addEventListener("beforeinstallprompt", function (e) {
    e.preventDefault();
    deferredInstallPrompt = e;
    updateInstallButtons();
  });

  window.addEventListener("appinstalled", function () {
    deferredInstallPrompt = null;
    updateInstallButtons();
    announce("앱이 설치되었습니다.");
  });

  if (btnInstall) btnInstall.addEventListener("click", triggerInstallPrompt);
  if (btnInstallJoin) btnInstallJoin.addEventListener("click", triggerInstallPrompt);

  if ("serviceWorker" in navigator) {
    window.addEventListener("load", function () {
      navigator.serviceWorker.register("/sw.js").catch(function (err) {
        console.warn("Service worker registration failed:", err);
      });
    });
  }

  window.addEventListener("online", function () {
    if (roomId) sendUpdate();
  });

  requestWakeLock();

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
