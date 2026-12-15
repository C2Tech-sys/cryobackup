/* policy.js - the device Policy tab (PL-Q). The page is complete without it: every row carries its editor behind a hidden
   checkbox (the form field o.<path>), the save bar is always there and the browser does the posting. This adds search, the
   Overridden filter, "Open all sections", the list of unsaved changes and a save bar that only shows when there is one.
   It makes no request and stores nothing: every state is read from the page itself, so Back and Forward cannot leave it stale. */
(function () {
  'use strict';
  var root = document.querySelector('.polrows');
  if (!root) { return; }
  var form = root.tagName === 'FORM' ? root : null;
  var tools = document.querySelector('.ptools');
  var rows = [].slice.call(root.querySelectorAll('.prow'));
  var sections = [].slice.call(root.querySelectorAll('.polsec'));
  var bar = root.querySelector('.savebar');
  var what = document.getElementById('ov-what');
  var reason = document.getElementById('ov-reason');
  var clearAll = document.getElementById('ov-clear-all');   // 1 when "Clear all overrides" marked everything for removal
  var expiry = document.getElementById('ov-exp');
  var q = document.getElementById('pol-q');
  var btnAll = document.getElementById('pol-all');
  var btnOv = document.getElementById('pol-ov');
  var btnOpen = document.getElementById('pol-open');
  var none = document.getElementById('pol-none');
  var opened = false;   // the bar was opened by "Change reason or expiry"
  var onlyOv = false;   // the Overridden filter
  var kept = null;      // which sections were open before a search or filter began

  function box(row) { return row.querySelector('.ovbox'); }
  function label(row) { var n = row.querySelector('.nm'); return n ? n.firstChild.textContent.trim() : row.dataset.path; }
  // A row is overridden when its box is ticked; a row with no box (read-only role, or a path the page has no control for)
  // is overridden when the stored override holds it.
  function overridden(row) { var b = box(row); return b ? b.checked : row.dataset.saved === '1'; }

  // A row differs from what is stored when its tick differs from the stored override (data-saved), or it is ticked and the
  // server says its value differs (after a refused save) or a control in its editor differs from its DOM default. Compared
  // with the page and not with a snapshot taken at load: Back and Forward restore ticks and text the server never rendered,
  // and after a refused save a row that was never stored is not a change when it is unticked.
  function changed(row) {
    var b = box(row);
    if (!b) { return false; }
    if (b.checked !== (row.dataset.saved === '1')) { return true; }
    if (!b.checked) { return false; }
    if (row.dataset.changed === '1') { return true; }
    return [].some.call(row.querySelectorAll('.pedit input, .pedit select, .pedit textarea'), function (c) {
      if (c.type === 'checkbox' || c.type === 'radio') { return c.checked !== c.defaultChecked; }
      if (c.tagName === 'SELECT') { return [].some.call(c.options, function (o) { return o.selected !== o.defaultSelected; }); }
      return c.value !== c.defaultValue;
    });
  }

  // The mode in force decides which of Interval and Fixed times is not used: the override's when its row is ticked, else the policy's,
  // which the row still shows in words.
  function mode() {
    var sel = root.querySelector('[name="f.schedule.mode"]');
    var row = sel && sel.closest('.prow');
    if (!sel) { return ''; }
    if (box(row).checked) { return sel.value; }
    var words = row.querySelector('.pv').textContent.trim(), v = '';
    [].forEach.call(sel.options, function (o) { if (o.text === words) { v = o.value; } });
    return v || sel.value;
  }
  function dim(row, text) {
    if (!row) { return; }
    var u = row.querySelector('.unused');
    row.classList.toggle('off', !!text);
    if (u) { u.hidden = !text; u.textContent = text; }
  }

  function plural(n) { return n + ' unsaved ' + (n === 1 ? 'change' : 'changes'); }

  function refresh() {
    var m = mode(), list = [], ticked = 0;
    rows.forEach(function (row) {
      var b = box(row), tag = row.querySelector('.tag');
      if (!b) { return; }
      if (b.checked) { ticked++; }
      var c = changed(row);
      if (c) { list.push(label(row)); }
      if (tag) {
        var t = !c ? '' : b.checked ? 'not saved' : row.dataset.saved === '1' ? 'will follow the policy' : '';
        tag.textContent = t;
        tag.hidden = !t;
      }
      [].forEach.call(row.querySelectorAll('.pedit .onoff'), function (w) {
        var cb = w.previousElementSibling;
        if (cb && cb.type === 'checkbox') { w.textContent = cb.checked ? 'On' : 'Off'; }
      });
    });
    var iv = root.querySelector('[data-path="schedule.interval_minutes"]');
    var fx = root.querySelector('[data-path="schedule.fixed_times"]');
    if (m) {
      dim(iv, m === 'fixed' ? 'Not used with fixed times' : '');
      dim(fx, m === 'interval' ? 'Not used in interval mode' : '');
    }
    var textChanged = !!form && ((reason && reason.value !== reason.defaultValue) || (expiry && expiry.value !== expiry.defaultValue));
    var dirty = !!form && (list.length > 0 || textChanged || opened || form.hasAttribute('data-dirty'));
    root.classList.toggle('dirty', dirty);
    // The reason is needed when a row is ticked, or when per-folder flags are stored and not being cleared: a save then keeps them.
    if (reason) { reason.required = ticked > 0 || (!!form && form.dataset.flags === '1' && !(clearAll && clearAll.value === '1')); }
    if (what) {
      var b1 = what.querySelector('b'), s1 = what.querySelector('span');
      if (list.length) { b1.textContent = plural(list.length); s1.textContent = list.join(', '); s1.title = s1.textContent; }
      else { b1.textContent = 'Reason or expiry'; s1.textContent = 'Edit them and press Save.'; }
    }
    counts();
  }

  function tops() { return sections.map(function (s) { return s.querySelector('details'); }); }
  function openLabel() {
    if (btnOpen) { btnOpen.textContent = tops().every(function (d) { return d.open; }) ? 'Close all sections' : 'Open all sections'; }
  }

  // The toolbar button and the section chips count the rows that are overridden now, ticked or stored.
  function counts() {
    var total = 0;
    sections.forEach(function (sec) {
      var n = [].filter.call(sec.querySelectorAll('.prow'), overridden).length;
      total += n;
      var chip = sec.querySelector('.chip'), note = sec.querySelector('.note');
      if (chip) { chip.hidden = !n; chip.querySelector('.n').textContent = n; }
      if (note) { note.hidden = n > 0; }
    });
    if (btnOv) { btnOv.querySelector('.n').textContent = total; }
  }

  // Search and the Overridden filter hide what does not match, and sections that are left empty; sections and Advanced lists
  // holding a match are opened so it can be seen. Turning both off puts back what was open.
  function filter() {
    var t = q ? q.value.trim().toLowerCase() : '';
    var active = !!t || onlyOv, shown = 0;
    if (active && !kept) {
      kept = sections.map(function (sec) { return [sec.querySelector('details'), sec.querySelector('details').open, sec.querySelector('details.adv2'), (sec.querySelector('details.adv2') || {}).open]; });
    }
    sections.forEach(function (sec) {
      var vis = 0, advVis = 0;
      [].forEach.call(sec.querySelectorAll('.prow'), function (row) {
        // Overridden: ticked now or stored, so a row just unticked stays in the list it is about to leave.
        var ok = (!t || (row.dataset.search || '').indexOf(t) >= 0) && (!onlyOv || overridden(row) || row.dataset.saved === '1');
        row.hidden = !ok;
        if (ok) { vis++; if (row.closest('.adv2')) { advVis++; } }
      });
      var adv = sec.querySelector('details.adv2');
      if (active) {
        sec.hidden = vis === 0;
        sec.querySelector('details').open = vis > 0;
        if (adv) { adv.hidden = advVis === 0; adv.open = advVis > 0; }
      } else {
        sec.hidden = false;
        if (adv) { adv.hidden = false; }
      }
      shown += vis;
    });
    if (!active && kept) {
      kept.forEach(function (k) { k[0].open = k[1]; if (k[2]) { k[2].open = k[3]; } });
      kept = null;
    }
    if (none) {
      none.hidden = shown > 0 || !active;
      none.textContent = t ? 'No setting matches.' : 'This device has no overrides.';
    }
    openLabel();
    if (btnAll) { btnAll.setAttribute('aria-pressed', String(!onlyOv)); }
    if (btnOv) { btnOv.setAttribute('aria-pressed', String(onlyOv)); }
  }

  root.addEventListener('input', refresh);
  root.addEventListener('change', function (e) {
    var b = e.target;
    if (clearAll && b.classList.contains('ovbox') && b.checked) { clearAll.value = ''; }
    refresh();
    // Ticking puts the caret in the row's editor; unticking leaves focus on the box.
    if (b.classList.contains('ovbox') && b.checked) {
      var c = b.closest('.prow').querySelector('.pedit input:not([type=hidden]), .pedit select, .pedit textarea');
      if (c) { c.focus(); }
    }
  });
  // Enter on an Override box toggles it; the browser would submit the form.
  root.addEventListener('keydown', function (e) {
    if (e.key === 'Enter' && e.target.classList && e.target.classList.contains('ovbox')) {
      e.preventDefault();
      e.target.click();
    }
  });
  window.addEventListener('pageshow', refresh);

  document.addEventListener('click', function (e) {
    var a = e.target.closest && e.target.closest('[data-act="openbar"]');
    if (a && reason) { e.preventDefault(); opened = true; refresh(); reason.focus(); }
  });
  // "Clear all overrides" marks every stored row for removal and shows the bar; Save confirms. With nothing the page can
  // untick (an expired override, or only settings it has no box for) the form posts as it is.
  var clear = document.getElementById('ov-clear');
  if (clear && form) {
    clear.addEventListener('submit', function (e) {
      var saved = rows.filter(function (r) { return box(r) && r.dataset.saved === '1'; });
      if (!saved.length) { return; }
      e.preventDefault();
      rows.forEach(function (r) { var b = box(r); if (b && b.checked) { b.checked = false; } });
      if (clearAll) { clearAll.value = '1'; }
      refresh(); // the unticked stored rows are changes, so the bar opens by itself
      // Focus goes to what the bar says, not to Save: a second Enter must not save the removal unread.
      if (what) { what.focus(); }
    });
  }

  if (q) { q.addEventListener('input', filter); }
  if (btnAll) { btnAll.addEventListener('click', function () { onlyOv = false; filter(); }); }
  if (btnOv) { btnOv.addEventListener('click', function () { onlyOv = true; filter(); }); }
  if (btnOpen) {
    btnOpen.addEventListener('click', function () {
      var all = tops().every(function (d) { return d.open; });
      tops().forEach(function (d) { d.open = !all; });
      openLabel();
    });
    // The label follows sections opened or closed by hand or by the filter (toggle does not bubble: capture it).
    root.addEventListener('toggle', function (e) { if (tops().indexOf(e.target) >= 0) { openLabel(); } }, true);
  }

  root.classList.add('js');
  if (tools) { tools.hidden = false; }
  refresh();
})();
