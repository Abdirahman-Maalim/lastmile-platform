// lastmile landing page: the login story, the network picker and the sign-up forms.
(function () {
  'use strict';

  // ---- Menu button on phones and tablets ----
  var menuBtn = document.getElementById('menuBtn');
  var menu = document.getElementById('menu');
  function openMenu(on) {
    menu.classList.toggle('open', on);
    menuBtn.setAttribute('aria-expanded', String(on));
    menuBtn.textContent = on ? 'Close' : 'Menu';
  }
  menuBtn.addEventListener('click', function () { openMenu(!menu.classList.contains('open')); });
  document.addEventListener('click', function (e) {
    if (e.target !== menuBtn && (!menu.contains(e.target) || e.target.closest('a'))) openMenu(false);
  });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && menu.classList.contains('open')) { openMenu(false); menuBtn.focus(); }
  });

  var $ = function (s, r) { return (r || document).querySelector(s); };
  var $$ = function (s, r) { return Array.prototype.slice.call((r || document).querySelectorAll(s)); };

  // ---- One login, watched by our phone ----
  var stepButtons = $$('.st');
  var step = 3, timer = null;
  var reduce = window.matchMedia('(prefers-reduced-motion: reduce)');

  function show(id, on) { var el = document.getElementById(id); if (el) el.hidden = !on; }

  function render() {
    stepButtons.forEach(function (b, k) {
      var on = k === step, done = k <= step;
      b.style.borderColor = on ? '#5EEAD4' : '#1E2A3D';
      b.style.background = on ? 'rgba(94,234,212,.08)' : '#0A101D';
      b.style.opacity = done ? '1' : '0.8';
      b.setAttribute('aria-current', on ? 'step' : 'false');
      var dot = $('.dot', b);
      dot.style.background = done ? '#5EEAD4' : '#24324A';
      dot.style.color = done ? '#04201C' : '#C9D3E3';
    });
    $('#clock').textContent = step >= 3 ? '09:41' : step >= 2 ? '09:16' : '09:14';
    $('#aTime').textContent = step === 1 ? '0:06' : '0:02';
    show('sWait', step === 0);
    show('sGot', step >= 1);
    show('aWait', step <= 1);
    show('aMiss', step >= 2);
    show('alertOn', step >= 3);
  }
  function stop() { if (timer) clearInterval(timer); timer = null; }
  function start() {
    stop(); step = 0; render();
    timer = setInterval(function () { step = (step + 1) % 4; render(); }, 2600);
  }
  stepButtons.forEach(function (b) {
    b.addEventListener('click', function () { stop(); step = Number(b.dataset.step); render(); });
  });
  $('#replay').addEventListener('click', function () {
    if (reduce.matches) { step = 3; render(); } else start();
  });
  reduce.addEventListener && reduce.addEventListener('change', function () {
    if (reduce.matches) { stop(); step = 3; render(); } else start();
  });
  // Only play once the section is on screen, so it starts from step 1 for the reader.
  var story = $('#story');
  if (!reduce.matches && 'IntersectionObserver' in window) {
    var io = new IntersectionObserver(function (entries) {
      entries.forEach(function (en) {
        if (en.isIntersecting && !timer) start();
        else if (!en.isIntersecting) { stop(); step = 3; render(); }
      });
    }, { threshold: 0.35 });
    io.observe(story);
  }
  render();

  // ---- Is it the network, or your provider? ----
  var nets = {
    Safaricom: { yours: '4.1s', ours: '3.6s', color: '#5EEAD4', verdict: 'All clear.', detail: 'Your codes arrive as fast as our own tests.' },
    Airtel: { yours: '38s', ours: '5.2s', color: '#FBBF24', verdict: 'Your sender is slow.', detail: 'The network is fine: our tests land in seconds. Check your provider\u2019s Airtel route.' },
    Telkom: { yours: '6.7s', ours: '6.1s', color: '#5EEAD4', verdict: 'All clear.', detail: 'Delivery is normal for this network.' }
  };
  function pick(name) {
    var d = nets[name];
    $$('.net').forEach(function (b) {
      var on = b.dataset.net === name;
      b.style.background = on ? '#5EEAD4' : 'transparent';
      b.style.color = on ? '#04201C' : '#E6EDF7';
      b.style.borderColor = on ? '#5EEAD4' : '#2A3850';
      b.setAttribute('aria-pressed', on ? 'true' : 'false');
    });
    $('#selName').textContent = name;
    $('#selYours').textContent = d.yours;
    $('#selYours').style.color = d.color;
    $('#selOurs').textContent = d.ours;
    $('#selVerdict').textContent = d.verdict;
    $('#selVerdict').style.color = d.color;
    $('#selDetail').textContent = d.detail;
  }
  $$('.net').forEach(function (b) { b.addEventListener('click', function () { pick(b.dataset.net); }); });
  pick('Airtel');

  // ---- Sign-up forms ----
  function signedUp() {
    $$('form.signup').forEach(function (f) { f.hidden = true; });
    $$('.done').forEach(function (d) { d.hidden = false; });
  }
  $$('form.signup').forEach(function (form) {
    form.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var err = $('.err', form), btn = $('button[type=submit]', form);
      err.hidden = true;
      btn.disabled = true;
      fetch(form.action, {
        method: 'POST',
        headers: { 'Accept': 'application/json' },
        body: new FormData(form)
      }).then(function (r) {
        return r.json().catch(function () { return {}; }).then(function (j) {
          if (!r.ok) throw new Error(j.error || 'Something went wrong. Please try again.');
        });
      }).then(signedUp).catch(function (e) {
        err.textContent = e.message || 'Something went wrong. Please try again.';
        err.hidden = false;
      }).then(function () { btn.disabled = false; });
    });
  });
})();
