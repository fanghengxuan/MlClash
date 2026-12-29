/* nodes view — spec 4.3 */
(function () {
  'use strict';
  var MM = window.MM = window.MM || {};
  MM.views = MM.views || {};

  var rootEl = null;
  var refs = null;
  var active = false;
  var loading = false;
  var loadingPromise = null;
  var loadedAt = 0;
  var errorMsg = '';
  var preview = false;
  var testingNodes = {};
  var testingGroups = {};
  var selecting = {};
  var testedMap = {};
  var testingAll = false;
  var skeletonTimer = null;
  var renderToken = 0;

  function setText(node, text) {
    if (!node) return;
    var s = String(text == null ? '' : text);
    if (node.textContent !== s) node.textContent = s;
  }

  function state() { return MM.store.state; }

  function clearKeyed(host) {
    if (!host) return;
    host.textContent = '';
    host.__mmKeyed = null;
  }

  function resolveGroup() {
    var groups = state().groups || [];
    if (!groups.length) return null;
    var name = state().ui.activeGroup;
    for (var i = 0; i < groups.length; i++) {
      if (groups[i].name === name) return groups[i];
    }
    return groups[0];
  }

  /* ---------- mount ---------- */
  function mount(root) {
    rootEl = root;
    root.innerHTML =
      '<div class="toolbar nodes-toolbar">' +
        '<label class="search">' + MM.icon('search') +
          '<input type="search" data-n="search" placeholder="搜索节点 / 订阅" aria-label="搜索节点" autocomplete="off" spellcheck="false">' +
          '<button class="clear hidden" type="button" data-n="clear" aria-label="清空搜索">' + MM.icon('close') + '</button>' +
        '</label>' +
        '<div class="toolbar-actions">' +
          '<button class="icon-btn" type="button" data-n="sort" aria-label="排序" title="排序">' + MM.icon('sort') + '</button>' +
        '</div>' +
      '</div>' +
      '<details class="card" data-n="evaluation"><summary>场景评估</summary>' +
        '<form>' +
          '<label><input name="enabled" type="checkbox"> 启用后台评估</label>' +
          '<label>必达 HTTPS 目标 <input name="target1" type="url"></label>' +
          '<label>预期状态 <input name="status1" type="number" min="200" max="399" value="200"></label>' +
          '<label>第二目标 <input name="target2" type="url"></label>' +
          '<label>预期状态 <input name="status2" type="number" min="200" max="399" value="204"></label>' +
          '<label>晚高峰开始小时 <input name="peakHour" type="number" min="0" max="23"></label>' +
          '<label>UTC 时差（分钟） <input name="utcOffset" type="number" step="15" min="-720" max="840"></label>' +
          '<label>出口地区 <input name="region" maxlength="2" placeholder="不限"></label>' +
          '<button class="btn btn-small" type="submit">保存场景</button>' +
          '<button class="btn btn-small" type="button" data-n="evaluationStats">查看评估</button>' +
          '<output aria-live="polite"></output>' +
        '</form><div data-n="evaluationResults"></div>' +
        '<form data-n="throughput"><label>节点 <select name="node"></select></label>' +
          '<button class="btn btn-small" type="submit">测试吞吐（最多 1 MiB）</button>' +
          '<output aria-live="polite"></output>' +
        '</form>' +
      '</details>' +
      '<div class="group-chips" data-n="chips" role="tablist" aria-label="代理组"></div>' +
      '<div class="toolbar-note hidden" data-n="preview"></div>' +
      '<div class="error-slot" data-n="errors"></div>' +
      '<div class="node-panel" data-n="panel">' +
        '<div class="node-pin" data-n="pin">' +
          '<div class="pin-main">' +
            '<div class="pin-title" data-n="pinTitle"></div>' +
            '<div class="pin-sub" data-n="pinSub"></div>' +
          '</div>' +
          '<button class="btn btn-tonal btn-small" type="button" data-n="pinTest">测速本组</button>' +
        '</div>' +
        '<div data-n="list"></div>' +
      '</div>' +
      '<div class="hidden" data-n="empty"></div>';

    refs = {
      search: root.querySelector('[data-n="search"]'),
      clear: root.querySelector('[data-n="clear"]'),
      sort: root.querySelector('[data-n="sort"]'),
      chips: root.querySelector('[data-n="chips"]'),
      preview: root.querySelector('[data-n="preview"]'),
      errors: root.querySelector('[data-n="errors"]'),
      panel: root.querySelector('[data-n="panel"]'),
      pinTitle: root.querySelector('[data-n="pinTitle"]'),
      pinSub: root.querySelector('[data-n="pinSub"]'),
      pinTest: root.querySelector('[data-n="pinTest"]'),
      list: root.querySelector('[data-n="list"]'),
      empty: root.querySelector('[data-n="empty"]')
    };

    bindEvaluation(root);

    var debounced = MM.debounce(function () {
      state().ui.nodeQuery = refs.search.value;
      refs.clear.classList.toggle('hidden', !refs.search.value);
      renderNodes();
    }, 120);

    refs.search.addEventListener('input', function () {
      refs.clear.classList.toggle('hidden', !refs.search.value);
      debounced();
    });
    refs.search.addEventListener('keydown', function (e) {
      if (e.key === 'Escape' && refs.search.value) {
        e.preventDefault();
        clearSearch();
      }
    });
    refs.clear.addEventListener('click', clearSearch);
    refs.sort.addEventListener('click', openSort);
    refs.pinTest.addEventListener('click', function () {
      var g = resolveGroup();
      if (g) testGroup(g);
    });
  }

  function bindEvaluation(root) {
    var details = root.querySelector('[data-n="evaluation"]');
    var form = details.querySelector('form');
    var fields = form.elements;
    var output = form.querySelector('output');
    var results = details.querySelector('[data-n="evaluationResults"]');
    var throughput = details.querySelector('[data-n="throughput"]');
    var throughputOutput = throughput.querySelector('output');

    function showStatus(d) {
      output.textContent = d.config.enabled ?
        ('已记录 ' + d.samples + ' 组采样 · ' + (d.samplingReady ? '可采样' : '等待资源')) : '评估已停用';
    }

    details.addEventListener('toggle', function () {
      if (!details.open) return;
      MM.api('/api/evaluation').then(function (d) {
        var cfg = d.config;
        fields.enabled.checked = cfg.enabled;
        fields.peakHour.value = cfg.peakHour;
        fields.utcOffset.value = cfg.utcOffsetMinutes;
        fields.region.value = cfg.region || '';
        [1, 2].forEach(function (i) {
          var target = (cfg.targets || [])[i - 1];
          fields['target' + i].value = target ? target.url : '';
          fields['status' + i].value = target ? target.status : (i === 1 ? 200 : 204);
        });
        showStatus(d);
      }).catch(function (err) { output.textContent = err.message; });
    });
    form.addEventListener('submit', function (event) {
      event.preventDefault();
      var targets = [1, 2].map(function (i) {
        return { url: fields['target' + i].value.trim(), status: Number(fields['status' + i].value) };
      }).filter(function (target) { return target.url; });
      MM.api('/api/evaluation', { method: 'PUT', body: {
        enabled: fields.enabled.checked, peakHour: Number(fields.peakHour.value),
        utcOffsetMinutes: Number(fields.utcOffset.value), region: fields.region.value.trim().toUpperCase(), targets: targets
      }}).then(function () {
        output.textContent = '场景已保存';
      }).catch(function (err) { output.textContent = err.message; });
    });
    details.querySelector('[data-n="evaluationStats"]').addEventListener('click', function () {
      MM.api('/api/evaluation?details=1').then(function (d) {
        showStatus(d);
        results.replaceChildren();
        throughput.elements.node.replaceChildren();
        (d.nodes || []).forEach(function (node) {
          var item = document.createElement('details');
          var summary = document.createElement('summary');
          summary.textContent = node.name + ' · ' + (node.qualified ? '合格' : '尚未合格');
          item.appendChild(summary);
          Object.keys(node.targets).forEach(function (host) {
            node.targets[host].forEach(function (stats, i) {
              var line = document.createElement('div');
              var count = stats.httpsSuccessAttempts || [0, 0];
              line.textContent = host + (i ? ' 晚高峰 ' : ' 离峰 ') + count[0] + '/' + count[1] +
                ' 成功，未知 ' + stats.unknownPairs + (stats.ttfbP95Ms === undefined ? '' :
                  '，P50 ' + stats.ttfbP50Ms + 'ms，P95 ' + stats.ttfbP95Ms + 'ms');
              item.appendChild(line);
            });
          });
          results.appendChild(item);
          throughput.elements.node.add(new Option(node.name, node.name));
        });
      }).catch(function (err) { output.textContent = err.message; });
    });
    throughput.addEventListener('submit', function (event) {
      event.preventDefault();
      var node = throughput.elements.node.value;
      if (!node) return;
      throughputOutput.textContent = '测试中…';
      MM.api('/api/evaluation/throughput', { method: 'POST', body: { node: node } }).then(function (d) {
        throughputOutput.textContent = d.bytes + ' 字节 / ' + d.elapsedMs + ' ms';
      }).catch(function (err) { throughputOutput.textContent = err.message; });
    });
  }

  function clearSearch() {
    refs.search.value = '';
    state().ui.nodeQuery = '';
    refs.clear.classList.add('hidden');
    renderNodes();
    try { refs.search.focus(); } catch (e) { /* ignore */ }
  }

  function openSort() {
    MM.ui.options({
      title: '排序节点',
      value: state().ui.nodeSort || 'default',
      items: [
        { label: '默认顺序', value: 'default', note: '按内核返回的分组顺序' },
        { label: '延迟从低到高', value: 'delay', note: '未测与超时排在最后' },
        { label: '按名称', value: 'name' }
      ]
    }).then(function (v) {
      if (v === undefined || v === null || v === false) return;
      state().ui.nodeSort = v;
      renderNodes();
    });
  }

  /* ---------- data ---------- */
  function refresh(force) {
    if (loadingPromise) return loadingPromise;
    if (!force && Date.now() - loadedAt < 8000 && (state().groups || []).length) {
      renderAll();
      return Promise.resolve();
    }
    loading = true;
    scheduleSkeleton();
    loadingPromise = MM.sched.once('nodes', function () {
      return MM.api('/api/nodes');
    }).then(function (d) {
      applyData(d);
      return d;
    }).catch(function (e) {
      setError(e && e.message ? e.message : '读取节点失败');
    }).finally(function () {
      loading = false;
      loadingPromise = null;
      if (skeletonTimer) { clearTimeout(skeletonTimer); skeletonTimer = null; }
      if (active) renderAll();
    });
    return loadingPromise;
  }

  function applyData(d) {
    var groups = (d && Array.isArray(d.groups)) ? d.groups : [];
    preview = !!(d && d.preview);
    groups.forEach(function (g) {
      (g.nodes || []).forEach(function (n) {
        if (Number(n.delay) > 0) testedMap[n.name] = true;
      });
    });
    MM.store.set({ groups: groups });
    loadedAt = Date.now();
    errorMsg = '';
    if (refs) refs.errors.textContent = '';
    if (active) renderAll();
  }

  function scheduleSkeleton() {
    if ((state().groups || []).length) return;
    if (skeletonTimer) clearTimeout(skeletonTimer);
    skeletonTimer = setTimeout(function () {
      skeletonTimer = null;
      if (active && loading && !(state().groups || []).length) showEmpty('skeleton');
    }, 400);
  }

  function setError(msg) {
    errorMsg = msg || '读取节点失败';
    if (!refs) return;
    refs.errors.textContent = '';
    if (!(state().groups || []).length) return;
    refs.errors.appendChild(MM.ui.errorBar(errorMsg, function () {
      errorMsg = '';
      refs.errors.textContent = '';
      return refresh(true);
    }));
  }

  /* ---------- rendering ---------- */
  function renderAll() {
    if (!refs) return;
    renderChips();
    renderPin();
    renderNodes();
  }

  function renderChips() {
    var groups = state().groups || [];
    var host = refs.chips;
    if (!groups.length) {
      clearKeyed(host);
      return;
    }
    MM.keyedList(host, groups, function (g) { return g.name; }, createChip, updateChip, { tag: 'node-chips' });
  }

  function createChip() {
    var b = document.createElement('button');
    b.type = 'button';
    b.className = 'group-chip';
    b.setAttribute('role', 'tab');
    b.innerHTML = '<span class="chip-name"></span><span class="cnt"></span>';
    b.__r = { name: b.querySelector('.chip-name'), cnt: b.querySelector('.cnt') };
    b.addEventListener('click', function () {
      var name = b.__name;
      if (!name) return;
      state().ui.activeGroup = name;
      renderAll();
    });
    return b;
  }

  function updateChip(b, group) {
    var current = resolveGroup();
    var on = !!current && current.name === group.name;
    b.__name = group.name;
    b.classList.toggle('active', on);
    b.setAttribute('aria-selected', on ? 'true' : 'false');
    setText(b.__r.name, group.name);
    setText(b.__r.cnt, String((group.nodes || []).length));
  }

  function renderPin() {
    var g = resolveGroup();
    if (!g) return;
    setText(refs.pinTitle, g.name);
    setText(refs.pinSub, '当前 ' + (g.now || '未选择') + ' · ' + (g.nodes || []).length + ' 个节点');
    var busy = !!testingGroups[g.name];
    refs.pinTest.disabled = busy || preview;
    setText(refs.pinTest, busy ? '测速中…' : '测速本组');
    refs.pinTest.title = preview ? '内核未运行，无法测速' : '';
    refs.preview.textContent = preview ? '内核未运行，显示订阅预览；启动后可切换节点与测速' : '';
    refs.preview.classList.toggle('hidden', !preview);
  }

  function rank(node) {
    var d = Number(node.delay) || 0;
    if (d > 0) return d;
    if (testedMap[node.name]) return 900000;
    return 1000000;
  }

  function filteredNodes(group) {
    var q = String(state().ui.nodeQuery || '').trim().toLowerCase();
    var arr = (group.nodes || []).slice();
    if (q) {
      arr = arr.filter(function (n) {
        return ((n.name || '') + ' ' + (n.sub || '') + ' ' + (n.type || '')).toLowerCase().indexOf(q) >= 0;
      });
    }
    var sort = state().ui.nodeSort || 'default';
    if (sort === 'delay') {
      arr.sort(function (a, b) {
        return rank(a) - rank(b) || String(a.name).localeCompare(String(b.name), 'zh');
      });
    } else if (sort === 'name') {
      arr.sort(function (a, b) { return String(a.name).localeCompare(String(b.name), 'zh'); });
    }
    return arr;
  }

  function qualityState(node) {
    var q = node && node.quality;
    if (q === 'good') return { cls: 'q-good', text: '良好', title: '出口 IP 未被标记为代理，风控站点兼容性最好' };
    if (q === 'normal') return { cls: 'q-normal', text: '一般', title: '机房/云 IP，未被标记为代理，部分严格风控站点可能挑剔' };
    if (q === 'risky') return { cls: 'q-risky', text: '有风险', title: '出口 IP 被公开库标记为代理/VPN/Tor，可能触发验证码或限制' };
    return { cls: 'q-none', text: '未测', title: '尚未检测该节点的出口 IP 质量' };
  }

  function delayState(node) {
    if (testingNodes[node.name]) return { cls: 'lat-testing', text: '测试…' };
    var d = Number(node.delay) || 0;
    if (d > 0) {
      return d < 600 ? { cls: 'lat-ok', text: d + ' ms' } : { cls: 'lat-warn', text: d + ' ms' };
    }
    if (testedMap[node.name]) return { cls: 'lat-err', text: '超时' };
    return { cls: 'lat-none', text: '未测' };
  }

  function keyOf(node) { return node.name; }

  function createRow() {
    var row = document.createElement('div');
    row.className = 'node-row';
    row.setAttribute('role', 'option');
    row.setAttribute('tabindex', '0');
    row.innerHTML =
      '<span class="node-check"></span>' +
      '<span class="node-well"></span>' +
      '<span class="node-main"><span class="node-name"></span><span class="node-sub"></span></span>' +
      '<span class="node-quality"></span>' +
      '<span class="lat node-delay"></span>' +
      '<button class="node-test" type="button" aria-label="测速">' + MM.icon('bolt') + '</button>';
    row.__r = {
      check: row.querySelector('.node-check'),
      well: row.querySelector('.node-well'),
      name: row.querySelector('.node-name'),
      sub: row.querySelector('.node-sub'),
      quality: row.querySelector('.node-quality'),
      delay: row.querySelector('.node-delay'),
      test: row.querySelector('.node-test')
    };
    row.addEventListener('click', function (e) {
      if (e.target.closest('.node-test')) return;
      selectNode(row.__group, row.__item);
    });
    row.addEventListener('keydown', function (e) {
      if (e.target.closest('.node-test')) return;
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault();
        selectNode(row.__group, row.__item);
      }
    });
    row.__r.test.addEventListener('click', function (e) {
      e.stopPropagation();
      testNode(row.__group, row.__item);
    });
    return row;
  }

  function updateRow(row, node, group) {
    var r = row.__r;
    row.__item = node;
    row.__group = group;
    var selected = group.now === node.name;
    var checkHTML = selected ? MM.icon('check') : '';
    if (r.check.innerHTML !== checkHTML) r.check.innerHTML = checkHTML;
    row.setAttribute('aria-selected', selected ? 'true' : 'false');
    setText(r.well, MM.protoShort(node.type));
    setText(r.name, node.name);
    var sub = node.type || '节点';
    if (node.sub) sub += ' · ' + node.sub;
    if (node.isGroup) sub += ' · 分组';
    setText(r.sub, sub);
    var info = delayState(node);
    r.delay.className = 'lat node-delay ' + info.cls;
    setText(r.delay, info.text);
    var q = qualityState(node);
    r.quality.className = 'node-quality ' + q.cls;
    setText(r.quality, node.isGroup ? '' : q.text);
    r.quality.title = node.isGroup ? '' : q.title;
    var testing = !!testingNodes[node.name];
    r.test.disabled = testing || !!node.isGroup || preview;
    r.test.classList.toggle('testing', testing);
    r.test.setAttribute('aria-label', '测速 ' + node.name);
    row.style.opacity = selecting[node.name] ? '0.7' : '';
  }

  function renderNodes() {
    if (!refs) return;
    var group = resolveGroup();
    if (!group) {
      showEmpty(errorMsg ? 'error' : 'no-groups');
      return;
    }
    var items = filteredNodes(group);
    if (!items.length) {
      if (String(state().ui.nodeQuery || '').trim()) showEmpty('search');
      else showEmpty('group-empty');
      return;
    }
    refs.empty.classList.add('hidden');
    refs.empty.textContent = '';
    refs.panel.classList.remove('hidden');

    var tag = 'nodes:' + group.name;
    var container = refs.list;
    var batch = MM.theme.isLowEnd() ? 50 : 100;
    var token = ++renderToken;
    var st = container.__mmKeyed;

    if (st && st.tag === tag) {
      MM.keyedList(container, items, keyOf, createRow, function (row, node) { updateRow(row, node, group); }, { tag: tag });
      return;
    }

    clearKeyed(container);
    if (items.length <= batch) {
      MM.keyedList(container, items, keyOf, createRow, function (row, node) { updateRow(row, node, group); }, { tag: tag });
      return;
    }

    var upto = batch;
    MM.keyedList(container, items.slice(0, upto), keyOf, createRow, function (row, node) { updateRow(row, node, group); }, { tag: tag });
    function next() {
      if (token !== renderToken || !active) return;
      upto = Math.min(items.length, upto + batch);
      MM.keyedList(container, items.slice(0, upto), keyOf, createRow, function (row, node) { updateRow(row, node, group); }, { tag: tag });
      if (upto < items.length) requestAnimationFrame(next);
    }
    requestAnimationFrame(next);
  }

  function showEmpty(kind) {
    if (!refs) return;
    refs.panel.classList.add('hidden');
    var host = refs.empty;
    host.classList.remove('hidden');
    host.textContent = '';
    if (kind === 'skeleton') {
      host.appendChild(MM.ui.skeleton('list'));
      return;
    }
    var opts;
    if (kind === 'error') {
      opts = {
        kind: 'error', icon: 'warning', title: '暂时读不到节点数据',
        text: errorMsg || '请稍后重试',
        cta: { label: '重试', onClick: function () { errorMsg = ''; refresh(true); } }
      };
    } else if (kind === 'search') {
      opts = {
        icon: 'search', title: '没有匹配的节点', text: '换个关键词试试',
        cta: { label: '清空搜索', onClick: clearSearch }
      };
    } else if (kind === 'group-empty') {
      opts = { icon: 'nodes', title: '该分组暂无节点', text: '换一个代理组，或更新订阅后重试' };
    } else {
      opts = {
        icon: 'nodes', title: '还没有可用节点', text: '添加订阅后节点会出现在这里',
        cta: { label: '去添加订阅', onClick: function () { MM.router.go('/subs'); } }
      };
    }
    host.appendChild(MM.ui.empty(opts));
  }

  /* ---------- actions ---------- */
  function selectNode(group, node) {
    if (!group || !node || node.isGroup) return;
    if (preview) { MM.ui.toast('内核未运行，无法切换节点', 'err'); return; }
    if (group.now === node.name || selecting[node.name]) return;
    selecting[node.name] = true;
    renderNodes();
    MM.api('/api/select', { method: 'PUT', body: { group: group.name, node: node.name } }).then(function () {
      group.now = node.name;
      MM.ui.toast('已切换到 ' + node.name, 'ok');
      renderPin();
      renderNodes();
    }).catch(function (e) {
      MM.ui.toast(e.message || '切换节点失败', 'err');
    }).finally(function () {
      delete selecting[node.name];
      renderNodes();
    });
  }

  function testNode(group, node) {
    if (!node || node.isGroup) return;
    if (preview) { MM.ui.toast('内核未运行，无法测速', 'err'); return; }
    if (testingNodes[node.name]) return;
    testingNodes[node.name] = true;
    renderNodes();
    MM.api('/api/delay?name=' + encodeURIComponent(node.name)).then(function (d) {
      node.delay = Number(d && d.delay) || 0;
      testedMap[node.name] = true;
      renderNodes();
    }).catch(function (e) {
      MM.ui.toast(e.message || '测速失败', 'err');
    }).finally(function () {
      delete testingNodes[node.name];
      if (active) renderNodes();
    });
  }

  function applyResults(results, names) {
    var set = {};
    names.forEach(function (n) { set[n] = true; });
    (state().groups || []).forEach(function (g) {
      (g.nodes || []).forEach(function (n) {
        if (set[n.name]) {
          n.delay = Number(results[n.name]) || 0;
          testedMap[n.name] = true;
        }
      });
    });
  }

  function testGroup(group) {
    if (!group) return;
    if (preview) { MM.ui.toast('内核未运行，无法测速', 'err'); return; }
    if (testingGroups[group.name]) return;
    var names = (group.nodes || []).filter(function (n) { return !n.isGroup; }).map(function (n) { return n.name; }).slice(0, 200);
    if (!names.length) { MM.ui.toast('该分组没有可测速节点', 'err'); return; }
    testingGroups[group.name] = true;
    names.forEach(function (n) { testingNodes[n] = true; });
    renderPin();
    renderNodes();
    MM.api('/api/delay', { method: 'POST', body: { names: names, group: group.name } }).then(function (d) {
      applyResults((d && d.results) || {}, names);
    }).catch(function (e) {
      MM.ui.toast(e.message || '批量测速失败', 'err');
    }).finally(function () {
      delete testingGroups[group.name];
      names.forEach(function (n) { delete testingNodes[n]; });
      if (active) { renderPin(); renderNodes(); }
    });
  }

  function testAll() {
    if (preview) { MM.ui.toast('内核未运行，无法测速', 'err'); return; }
    if (testingAll) return;
    var seen = {};
    var names = [];
    (state().groups || []).forEach(function (g) {
      (g.nodes || []).forEach(function (n) {
        if (!n.isGroup && !seen[n.name] && names.length < 200) {
          seen[n.name] = true;
          names.push(n.name);
        }
      });
    });
    if (!names.length) { MM.ui.toast('没有可测速的节点', 'err'); return; }
    testingAll = true;
    names.forEach(function (n) { testingNodes[n] = true; });
    renderNodes();
    MM.api('/api/delay', { method: 'POST', body: { names: names } }).then(function (d) {
      applyResults((d && d.results) || {}, names);
      MM.ui.toast('测速完成', 'ok');
    }).catch(function (e) {
      MM.ui.toast(e.message || '批量测速失败', 'err');
    }).finally(function () {
      testingAll = false;
      names.forEach(function (n) { delete testingNodes[n]; });
      if (active) { renderPin(); renderNodes(); }
      MM.router.refreshActions();
    });
  }

  /* ---------- lifecycle ---------- */
  function activate(ctx, sec) {
    if (!rootEl) rootEl = sec;
    if (!refs) return;
    active = true;
    var q = ctx && ctx.query ? ctx.query.q : undefined;
    if (q !== undefined && q !== null && refs.search.value !== String(q)) {
      refs.search.value = String(q);
      state().ui.nodeQuery = String(q);
      refs.clear.classList.toggle('hidden', !refs.search.value);
    }
    renderAll();
    refresh(false);
  }

  function deactivate() {
    active = false;
    renderToken++;
    if (skeletonTimer) { clearTimeout(skeletonTimer); skeletonTimer = null; }
  }

  MM.views.nodes = {
    title: function () { return MM.router.TITLES.nodes; },
    mount: mount,
    activate: activate,
    deactivate: deactivate,
    refresh: refresh,
    actions: function () {
      return [
        {
          icon: 'search', label: '搜索', desktopOnly: true,
          onClick: function () { try { refs.search.focus(); } catch (e) { /* ignore */ } }
        },
        { icon: 'sort', label: '排序', desktopOnly: true, onClick: openSort },
        { id: 'nodesTestAll', icon: 'bolt', label: '全部测速', primary: true, onClick: testAll }
      ];
    }
  };
})();
