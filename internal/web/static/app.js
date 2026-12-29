let token = localStorage.getItem('tars_web_token') || '';
let currentSession = localStorage.getItem('tars_web_session') || 'console';
let currentAbort = null;
let mediaRecorder = null;
let recordedChunks = [];
let currentDocMeta = null;

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, c => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
  }[c]));
}

function renderInlineMarkdown(escapedLine) {
  return escapedLine
    .replace(/`([^`]+)`/g, '<code>$1</code>')
    .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
    .replace(/\[([^\[\]|]+\|\s*(?:page|section|part|note|audio|\d{2}:\d{2})[^\]]*)\]/gi, '<span class="md-cite">$1</span>');
}

// 100% XSS-safe lightweight Markdown renderer: escapes all HTML first, then parses blocks.
function renderMarkdown(raw) {
  const src = String(raw || '').replace(/\r\n/g, '\n');
  const codeBlocks = [];
  const withPlaceholders = src.replace(/```([a-zA-Z0-9_-]*)\n([\s\S]*?)```/g, (_, _lang, code) => {
    const idx = codeBlocks.length;
    codeBlocks.push(`<pre><code>${esc(code.replace(/\n$/, ''))}</code></pre>`);
    return `\n@@CODEBLOCK_${idx}@@\n`;
  });

  const lines = withPlaceholders.split('\n');
  const html = [];
  let i = 0;

  while (i < lines.length) {
    const line = lines[i];
    const trimmed = line.trim();
    if (!trimmed) { i++; continue; }

    const cbMatch = trimmed.match(/^@@CODEBLOCK_(\d+)@@$/);
    if (cbMatch) {
      html.push(codeBlocks[Number(cbMatch[1])]);
      i++;
      continue;
    }

    // Markdown table: header row starting/containing '|' followed by separator row '---'
    if (trimmed.includes('|') && i + 1 < lines.length && /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)+\|?\s*$/.test(lines[i + 1])) {
      const parseRow = r => r.trim().replace(/^\|/, '').replace(/\|$/, '').split('|').map(c => renderInlineMarkdown(esc(c.trim())));
      const headers = parseRow(trimmed);
      i += 2;
      const rows = [];
      while (i < lines.length && lines[i].trim().includes('|')) {
        rows.push(parseRow(lines[i]));
        i++;
      }
      const thead = '<thead><tr>' + headers.map(h => `<th>${h}</th>`).join('') + '</tr></thead>';
      const tbody = '<tbody>' + rows.map(r => '<tr>' + headers.map((_, ci) => `<td>${r[ci] ?? ''}</td>`).join('') + '</tr>').join('') + '</tbody>';
      html.push(`<div class="md-table-wrap"><table>${thead}${tbody}</table></div>`);
      continue;
    }

    // Headings
    const hMatch = trimmed.match(/^(#{1,4})\s+(.+)$/);
    if (hMatch) {
      const lvl = Math.min(4, hMatch[1].length);
      html.push(`<h${lvl}>${renderInlineMarkdown(esc(hMatch[2]))}</h${lvl}>`);
      i++;
      continue;
    }

    // Unordered list
    if (/^[-*•]\s+/.test(trimmed)) {
      const items = [];
      while (i < lines.length && /^\s*[-*•]\s+/.test(lines[i])) {
        items.push(`<li>${renderInlineMarkdown(esc(lines[i].replace(/^\s*[-*•]\s+/, '')))}</li>`);
        i++;
      }
      html.push(`<ul>${items.join('')}</ul>`);
      continue;
    }

    // Ordered list
    if (/^\d+\.\s+/.test(trimmed)) {
      const items = [];
      while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
        items.push(`<li>${renderInlineMarkdown(esc(lines[i].replace(/^\s*\d+\.\s+/, '')))}</li>`);
        i++;
      }
      html.push(`<ol>${items.join('')}</ol>`);
      continue;
    }

    // Paragraph (group consecutive plain lines)
    const para = [];
    while (i < lines.length) {
      const cur = lines[i].trim();
      if (!cur || /^#{1,4}\s+/.test(cur) || /^[-*•]\s+/.test(cur) || /^\d+\.\s+/.test(cur) || /^@@CODEBLOCK_\d+@@$/.test(cur)) break;
      if (cur.includes('|') && i + 1 < lines.length && /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)+\|?\s*$/.test(lines[i + 1])) break;
      para.push(renderInlineMarkdown(esc(lines[i])));
      i++;
    }
    html.push(`<p>${para.join('<br />')}</p>`);
  }

  return html.join('');
}

function toast(msg) {
  const el = document.getElementById('toast');
  el.textContent = msg;
  el.style.display = 'block';
  clearTimeout(el._t);
  el._t = setTimeout(() => { el.style.display = 'none'; }, 3000);
}

function promptToken() {
  const bar = document.getElementById('authBar');
  bar.style.display = bar.style.display === 'flex' ? 'none' : 'flex';
  document.getElementById('tokenInput').value = token;
}

function saveToken() {
  token = document.getElementById('tokenInput').value.trim();
  localStorage.setItem('tars_web_token', token);
  document.getElementById('authBar').style.display = 'none';
  refreshAll();
}

function toggleSidebar() {
  document.getElementById('sessionSidebar').classList.toggle('open');
}

function autoResize(el) {
  el.style.height = 'auto';
  el.style.height = Math.min(el.scrollHeight, 160) + 'px';
}

function handleChatKey(e) {
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
    e.preventDefault();
    sendChat();
  }
}

function authHeaders(extra = {}) {
  const h = Object.assign({}, extra);
  if (token) h['Authorization'] = 'Bearer ' + token;
  return h;
}

async function api(path, opts = {}) {
  const res = await fetch(path, Object.assign({}, opts, { headers: authHeaders(opts.headers) }));
  if (res.status === 401) {
    document.getElementById('authBar').style.display = 'flex';
    throw new Error('需要认证令牌');
  }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}

function showTab(id, btn) {
  document.querySelectorAll('.tab').forEach(t => t.classList.remove('active'));
  document.querySelectorAll('nav button.tab-btn').forEach(b => b.classList.remove('active'));
  document.getElementById('tab-' + id).classList.add('active');
  if (btn) btn.classList.add('active');
  document.getElementById('mainArea').classList.toggle('chat-mode', id === 'chat');
  document.getElementById('sessionSidebar').classList.remove('open');
  if (id === 'kb') { loadDocs(); }
  if (id === 'todos') { loadTodos(); loadMemories(); }
  if (id === 'sys') { loadStatus(); loadPrivacy(); loadPlugins(); loadAudit(); loadBlocklists(); }
}

function appendMsg(role, text) {
  const box = document.getElementById('chatBox');
  const div = document.createElement('div');
  div.className = 'msg ' + role;
  if (role === 'bot') {
    const body = document.createElement('div');
    body.className = 'md-body';
    body.innerHTML = renderMarkdown(text);
    div.appendChild(body);
  } else {
    div.textContent = text;
  }
  box.appendChild(div);
  box.scrollTop = box.scrollHeight;
  return div;
}

async function loadSessions() {
  const listEl = document.getElementById('sessionList');
  try {
    const res = await api('/api/sessions');
    const sessions = res.sessions || [];
    const hasCurrent = sessions.some(s => s.key === 'web:' + currentSession);
    const items = hasCurrent ? sessions : [{ key: 'web:' + currentSession, title: currentSession === 'console' ? '默认对话' : currentSession, message_count: 0 }, ...sessions];
    listEl.innerHTML = items.map(s => {
      const shortId = s.key.replace(/^web:/, '');
      const active = shortId === currentSession ? ' active' : '';
      const label = s.title || (shortId === 'console' ? '默认对话' : shortId);
      return `<div class="sess-item${active}" onclick="selectSession('${esc(shortId)}')">
        <span class="sess-title" title="${esc(label)}">${esc(label)}</span>
        <button class="sess-del" onclick="event.stopPropagation();deleteSession('${esc(shortId)}')" title="删除会话">✕</button>
      </div>`;
    }).join('');
  } catch (e) {}
}

async function selectSession(id) {
  currentSession = id || 'console';
  localStorage.setItem('tars_web_session', currentSession);
  document.getElementById('chatHeaderTitle').textContent = '会话：' + (currentSession === 'console' ? '默认对话' : currentSession);
  document.getElementById('sessionSidebar').classList.remove('open');
  await loadSessionHistory();
  loadSessions();
}

function newSession() {
  const name = prompt('输入新会话名称（如：项目复盘 / 日常备忘）：', 'session_' + new Date().toISOString().slice(11, 19).replace(/:/g, ''));
  if (!name || !name.trim()) return;
  selectSession(name.trim());
}

async function deleteSession(id) {
  try {
    await api('/api/sessions?session=' + encodeURIComponent(id), { method: 'DELETE' });
    if (currentSession === id) {
      currentSession = 'console';
      localStorage.setItem('tars_web_session', currentSession);
    }
    await loadSessionHistory();
    loadSessions();
    toast('会话已删除');
  } catch (e) { toast(e.message); }
}

async function loadSessionHistory() {
  const box = document.getElementById('chatBox');
  box.innerHTML = '';
  try {
    const res = await api('/api/sessions/history?session=' + encodeURIComponent(currentSession));
    const msgs = res.messages || [];
    if (msgs.length === 0) {
      appendMsg('sys', 'TARS 本地助理已就绪。试试点击上方技能模式，输入 /status、/kb，或直接针对已上传的 PDF / DOCX / 录音提问。');
      return;
    }
    for (const m of msgs) {
      appendMsg(m.role === 'user' ? 'user' : 'bot', m.content);
    }
  } catch (e) {
    appendMsg('sys', 'TARS 本地助理已就绪。');
  }
}

function stopGeneration() {
  if (currentAbort) {
    currentAbort.abort();
    currentAbort = null;
  }
  stopAudio(true);
}

async function stopAudio(silent = false) {
  try {
    const res = await api('/api/audio/stop', { method: 'POST' });
    if (!silent) toast(res.stopped ? '已立即停止本地语音播报' : '当前无正在播报的语音');
  } catch (e) {
    if (!silent) toast(e.message);
  }
}

async function sendChat() {
  const inp = document.getElementById('chatInput');
  const text = inp.value.trim();
  if (!text || currentAbort) return;
  inp.value = '';
  inp.style.height = 'auto';
  appendMsg('user', text);

  const box = document.getElementById('chatBox');
  const botDiv = document.createElement('div');
  botDiv.className = 'msg bot';
  const traceEl = document.createElement('div');
  traceEl.className = 'tool-trace';
  traceEl.textContent = '思考中...';
  const bodyEl = document.createElement('div');
  bodyEl.className = 'md-body';
  botDiv.appendChild(traceEl);
  botDiv.appendChild(bodyEl);
  box.appendChild(botDiv);
  box.scrollTop = box.scrollHeight;

  const sendBtn = document.getElementById('sendBtn');
  const stopBtn = document.getElementById('stopGenBtn');
  sendBtn.style.display = 'none';
  stopBtn.style.display = 'inline-block';

  currentAbort = new AbortController();
  let rawReply = '';
  try {
    const res = await fetch('/api/chat/stream', {
      method: 'POST',
      headers: authHeaders({ 'Content-Type': 'application/json' }),
      body: JSON.stringify({ text, session: 'web:' + currentSession }),
      signal: currentAbort.signal
    });
    if (res.status === 401) {
      document.getElementById('authBar').style.display = 'flex';
      throw new Error('需要认证令牌');
    }
    if (!res.ok) {
      const d = await res.json().catch(() => ({}));
      throw new Error(d.error || ('HTTP ' + res.status));
    }

    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buf = '';
    const toolsUsed = [];

    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      const frames = buf.split('\n\n');
      buf = frames.pop() || '';
      for (const frame of frames) {
        const line = frame.split('\n').find(l => l.startsWith('data:'));
        if (!line) continue;
        const ev = JSON.parse(line.slice(5).trim());
        if (ev.type === 'tool') {
          toolsUsed.push(ev.tool || ev.text);
          traceEl.textContent = '工具调用: ' + toolsUsed.join(' → ');
        } else if (ev.type === 'delta') {
          if (!rawReply && toolsUsed.length === 0) traceEl.style.display = 'none';
          rawReply += ev.text || '';
          bodyEl.innerHTML = renderMarkdown(rawReply);
          box.scrollTop = box.scrollHeight;
        } else if (ev.type === 'done') {
          if (!rawReply && ev.text) {
            rawReply = ev.text;
            bodyEl.innerHTML = renderMarkdown(rawReply);
          }
          if (toolsUsed.length === 0) traceEl.style.display = 'none';
        } else if (ev.type === 'error') {
          throw new Error(ev.text || '推理出错');
        }
      }
    }
    loadSessions();
    loadPrivacy();
  } catch (e) {
    if (e.name === 'AbortError') {
      traceEl.textContent = '已手动停止生成';
      if (!rawReply) bodyEl.textContent = '（已中断）';
    } else {
      botDiv.remove();
      appendMsg('sys', '错误: ' + e.message);
    }
  } finally {
    currentAbort = null;
    sendBtn.style.display = 'inline-block';
    stopBtn.style.display = 'none';
    inp.focus();
  }
}

async function toggleRecord() {
  const btn = document.getElementById('recBtn');
  const st = document.getElementById('recStatus');
  if (mediaRecorder && mediaRecorder.state === 'recording') {
    mediaRecorder.stop();
    btn.textContent = '录音归档';
    btn.classList.remove('danger');
    return;
  }
  if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
    toast('当前浏览器不支持麦克风录音（局域网访问请开启 Web TLS / HTTPS）');
    return;
  }
  try {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    recordedChunks = [];
    mediaRecorder = new MediaRecorder(stream);
    mediaRecorder.ondataavailable = e => { if (e.data.size > 0) recordedChunks.push(e.data); };
    mediaRecorder.onstop = async () => {
      stream.getTracks().forEach(t => t.stop());
      const blob = new Blob(recordedChunks, { type: mediaRecorder.mimeType || 'audio/webm' });
      const ext = blob.type.includes('mp4') ? 'm4a' : 'webm';
      const fname = 'voice_' + new Date().toISOString().replace(/[:.]/g, '-') + '.' + ext;
      st.textContent = '正在上传并本地转写归档 ' + fname + ' ...';
      const fd = new FormData();
      fd.append('file', blob, fname);
      try {
        const res = await api('/api/upload', { method: 'POST', body: fd });
        st.textContent = '已归档: ' + res.archive_path + ' (' + res.chunk_count + ' chunks)';
        appendMsg('sys', '录音已转写归档至知识库：' + res.archive_path + ' — ' + (res.summary || ''));
        toast('录音归档成功');
      } catch (e) {
        st.textContent = '录音归档失败: ' + e.message;
      }
    };
    mediaRecorder.start();
    btn.textContent = '停止归档';
    btn.classList.add('danger');
    st.textContent = '正在本地录音...';
  } catch (e) {
    toast('无法访问麦克风: ' + e.message);
  }
}

const dz = document.getElementById('dropzone');
if (dz) {
  dz.addEventListener('dragover', e => { e.preventDefault(); dz.classList.add('drag'); });
  dz.addEventListener('dragleave', () => dz.classList.remove('drag'));
  dz.addEventListener('drop', e => { e.preventDefault(); dz.classList.remove('drag'); uploadFiles(e.dataTransfer.files); });
}

async function uploadFiles(files) {
  const log = document.getElementById('uploadLog');
  log.textContent = '';
  for (const f of files) {
    const fd = new FormData();
    fd.append('file', f, f.name);
    try {
      const res = await api('/api/upload', { method: 'POST', body: fd });
      log.textContent += `[OK] ${res.title} -> ${res.archive_path} (${res.chunk_count} chunks${res.skipped ? ', duplicate' : ''})\n`;
    } catch (e) {
      log.textContent += `[ERR] ${f.name}: ${e.message}\n`;
    }
  }
  loadDocs();
  loadStatus();
}

async function ingestNote() {
  const title = document.getElementById('noteTitle').value.trim();
  const content = document.getElementById('noteContent').value.trim();
  const tags = document.getElementById('noteTags').value.trim();
  if (!title || !content) { toast('标题和正文不能为空'); return; }
  try {
    await api('/api/knowledge/note', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ title, content, tags })
    });
    document.getElementById('noteTitle').value = '';
    document.getElementById('noteContent').value = '';
    toast('笔记已入库');
    loadDocs();
  } catch (e) { toast(e.message); }
}

async function searchKB() {
  const q = document.getElementById('kbQuery').value.trim();
  const box = document.getElementById('kbHits');
  try {
    const res = await api('/api/knowledge/search?q=' + encodeURIComponent(q));
    if (!res.hits || res.hits.length === 0) {
      box.innerHTML = '<div class="item" style="color:var(--muted)">未命中匹配片段。</div>';
      return;
    }
    box.innerHTML = res.hits.map(h => `
      <div class="item clickable" onclick="openDocModal(${h.doc_id})">
        <div class="item-meta">
          <span class="badge">${esc(h.doc_type)}</span>
          <strong>${esc(h.title)}</strong>
          <span class="badge">${esc(h.locator)}</span>
          <span class="mono">${esc(h.archive_path || '')}</span>
        </div>
        <div class="md-body" style="font-size:13px;">${renderMarkdown(h.content)}</div>
      </div>`).join('');
  } catch (e) { toast(e.message); }
}

async function loadDocs() {
  const box = document.getElementById('kbDocs');
  try {
    const res = await api('/api/knowledge/docs');
    if (!res.docs || res.docs.length === 0) {
      box.innerHTML = '<div class="item" style="color:var(--muted)">暂无归档文档。把文件拖到上方区域或放入 workspace/inbox/ 即可自动索引。</div>';
      return;
    }
    box.innerHTML = res.docs.map(d => `
      <div class="item clickable" onclick="openDocModal(${d.id})">
        <div class="item-meta">
          <span class="badge">${esc(d.doc_type)}</span>
          <strong>#${d.id} ${esc(d.title)}</strong>
          <span>${d.chunk_count} chunks</span>
          <span class="mono">${esc(d.archive_path || '')}</span>
        </div>
        <div style="font-size:13px;color:var(--muted);">${esc(d.summary || '')}</div>
      </div>`).join('');
  } catch (e) {}
}

let currentAudioURL = null;

function parseStartSeconds(locator) {
  const m = String(locator || '').match(/(\d{1,2}):(\d{2})/);
  if (!m) return null;
  return parseInt(m[1], 10) * 60 + parseInt(m[2], 10);
}

function seekDocAudio(sec) {
  const audio = document.getElementById('docAudioPlayer');
  if (!audio || !audio.src) return;
  audio.currentTime = Math.max(0, sec);
  audio.play().catch(() => {});
}

async function openDocModal(docId) {
  try {
    const res = await api('/api/knowledge/doc?id=' + encodeURIComponent(docId));
    const d = res.doc;
    currentDocMeta = d;
    document.getElementById('docModalTitle').textContent = `#${d.id} ${d.title} (${d.doc_type})`;
    const hasFile = Boolean(d.archive_path);
    document.getElementById('docDownloadBtn').style.display = hasFile ? 'inline-block' : 'none';
    document.getElementById('docReindexBtn').style.display = hasFile ? 'inline-block' : 'none';

    const audioWrap = document.getElementById('docAudioWrap');
    const audioEl = document.getElementById('docAudioPlayer');
    if (currentAudioURL) { URL.revokeObjectURL(currentAudioURL); currentAudioURL = null; }
    audioEl.removeAttribute('src');
    audioWrap.style.display = 'none';

    if (d.doc_type === 'audio' && hasFile) {
      try {
        const resp = await fetch('/api/knowledge/file?id=' + encodeURIComponent(d.id) + '&inline=1', { headers: authHeaders() });
        if (resp.ok) {
          const blob = await resp.blob();
          currentAudioURL = URL.createObjectURL(blob);
          audioEl.src = currentAudioURL;
          audioWrap.style.display = 'block';
        }
      } catch (e) {}
    }

    document.getElementById('docModalBody').innerHTML = (res.chunks || []).map(c => {
      const startSec = d.doc_type === 'audio' ? parseStartSeconds(c.locator) : null;
      const playBtn = startSec !== null
        ? `<button class="btn secondary" style="padding:2px 8px;font-size:11px;" onclick="seekDocAudio(${startSec})">▶ 跳至 ${esc(c.locator.split('-')[0])}</button>`
        : '';
      return `<div class="item">
        <div class="item-meta"><span class="badge">${esc(c.locator)}</span><span class="mono">chunk #${c.chunk_index}</span>${playBtn}</div>
        <div class="md-body" style="font-size:13px;">${renderMarkdown(c.content)}</div>
      </div>`;
    }).join('') || '<div class="item">无切片内容</div>';
    document.getElementById('docModal').classList.add('open');
  } catch (e) { toast(e.message); }
}

async function reindexCurrentDoc() {
  if (!currentDocMeta) return;
  try {
    toast('正在重新解析并更新索引...');
    await api('/api/knowledge/reindex?id=' + encodeURIComponent(currentDocMeta.id), { method: 'POST' });
    toast('重新解析完成');
    await openDocModal(currentDocMeta.id);
    loadDocs();
  } catch (e) { toast(e.message); }
}

async function deleteCurrentDoc() {
  if (!currentDocMeta) return;
  if (!confirm(`确定删除知识库文档「${currentDocMeta.title}」及其归档原件？`)) return;
  try {
    await api('/api/knowledge/doc?id=' + encodeURIComponent(currentDocMeta.id) + '&delete_file=1', { method: 'DELETE' });
    closeDocModal();
    toast('文档已删除');
    loadDocs();
    loadStatus();
  } catch (e) { toast(e.message); }
}

async function downloadCurrentDoc() {
  if (!currentDocMeta) return;
  try {
    const res = await fetch('/api/knowledge/file?id=' + encodeURIComponent(currentDocMeta.id), { headers: authHeaders() });
    if (!res.ok) throw new Error('下载失败 HTTP ' + res.status);
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = currentDocMeta.title || 'document';
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 5000);
  } catch (e) { toast(e.message); }
}

function closeDocModal() {
  const audioEl = document.getElementById('docAudioPlayer');
  if (audioEl) { audioEl.pause(); audioEl.removeAttribute('src'); }
  if (currentAudioURL) { URL.revokeObjectURL(currentAudioURL); currentAudioURL = null; }
  document.getElementById('docModal').classList.remove('open');
}

async function loadPrivacy() {
  const pill = document.getElementById('privacyPill');
  const pre = document.getElementById('privacyStatus');
  const box = document.getElementById('piiEditorBox');
  try {
    const p = await api('/api/privacy');
    pre.textContent = JSON.stringify(p, null, 2);
    pill.classList.remove('safe', 'warn');
    if (p.mode === 'tars-agent') {
      const cnt = (p.usage && p.usage.pii_redactions) || 0;
      pill.textContent = `脱敏网关 · 已拦截 ${cnt} 项 PII`;
      pill.classList.add('safe');
      box.style.display = 'block';
      const ent = await api('/api/privacy/entities').catch(() => null);
      if (ent && Array.isArray(ent.custom_entities)) {
        document.getElementById('piiEntitiesText').value = ent.custom_entities.join('\n');
      }
    } else if (p.mode === 'local-llm') {
      pill.textContent = '纯本地模型（零数据出境）';
      pill.classList.add('safe');
      box.style.display = 'none';
    } else {
      pill.textContent = '直连云端（建议接入 tars-agent 脱敏）';
      pill.classList.add('warn');
      box.style.display = 'none';
    }
  } catch (e) {}
}

async function savePIIEntities() {
  const lines = document.getElementById('piiEntitiesText').value.split('\n').map(s => s.trim()).filter(Boolean);
  try {
    await api('/api/privacy/entities', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ custom_entities: lines })
    });
    toast('自定义脱敏实体已实时同步至 tars-agent');
    loadPrivacy();
  } catch (e) { toast(e.message); }
}

async function triggerBackup() {
  const st = document.getElementById('backupStatus');
  st.textContent = '正在执行 SQLite 一致性热备与知识库打包...';
  try {
    const res = await api('/api/backup', { method: 'POST' });
    st.textContent = `备份完成: ${res.path} (${res.file_count} files)`;
    toast('一致性备份完成');
  } catch (e) {
    st.textContent = '备份失败: ' + e.message;
  }
}

async function loadTodos() {
  const box = document.getElementById('todoList');
  try {
    const res = await api('/api/todos');
    box.innerHTML = (res.todos || []).map(t => `
      <div class="item row" style="justify-content:space-between;">
        <span style="${t.done ? 'text-decoration:line-through;color:var(--muted)' : ''}">#${t.id} ${esc(t.text)}</span>
        ${t.done ? '<span class="badge">done</span>' : `<button class="btn secondary" onclick="doneTodo(${t.id})">完成</button>`}
      </div>`).join('') || '<div class="item" style="color:var(--muted)">暂无待办。</div>';
  } catch (e) {}
}

async function addTodo() {
  const inp = document.getElementById('todoInput');
  if (!inp.value.trim()) return;
  await api('/api/todos', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ text: inp.value.trim() }) });
  inp.value = '';
  loadTodos();
}

async function doneTodo(id) {
  await api('/api/todos/done', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ id }) });
  loadTodos();
}

async function loadMemories() {
  const box = document.getElementById('memList');
  try {
    const res = await api('/api/memories');
    box.innerHTML = (res.memories || []).map(m => `
      <div class="item row" style="justify-content:space-between;align-items:flex-start;">
        <div style="flex:1;">
          <div class="item-meta"><span class="badge">${esc(m.category)}</span><span>#${m.id}</span></div>
          <div>${esc(m.content)}</div>
        </div>
        <button class="btn secondary" style="padding:4px 9px;font-size:12px;" onclick="deleteMemory(${m.id})">删除</button>
      </div>`).join('') || '<div class="item" style="color:var(--muted)">暂无记忆。</div>';
  } catch (e) {}
}

async function deleteMemory(id) {
  try {
    await api('/api/memories?id=' + encodeURIComponent(id), { method: 'DELETE' });
    toast('记忆已删除');
    loadMemories();
    loadStatus();
  } catch (e) { toast(e.message); }
}

async function addMemory() {
  const content = document.getElementById('memContent').value.trim();
  const category = document.getElementById('memCat').value.trim() || 'general';
  if (!content) return;
  await api('/api/memories', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ content, category }) });
  document.getElementById('memContent').value = '';
  loadMemories();
}

async function loadStatus() {
  try {
    const s = await api('/api/status');
    document.getElementById('hdrStats').textContent = `Docs: ${s.knowledge_docs} · Mem: ${s.memories} · MCP: ${s.mcp_tools}`;
    document.getElementById('sysStatus').textContent = JSON.stringify(s, null, 2);
  } catch (e) {}
}

async function loadPlugins() {
  const box = document.getElementById('pluginList');
  try {
    const res = await api('/api/plugins');
    box.innerHTML = (res.plugins || []).map(p => `
      <div class="item row" style="justify-content:space-between;">
        <div><strong>${esc(p.name)}</strong> <span class="badge">${esc(p.kind)}</span> <span class="mono">${esc(p.version || '')}</span></div>
        <button class="btn secondary" onclick="togglePlugin('${esc(p.name)}', ${!p.enabled})">${p.enabled ? '停用' : '启用'}</button>
      </div>`).join('') || '<div class="item" style="color:var(--muted)">~/.tars/plugins 下暂无扩展插件。</div>';
  } catch (e) {}
}

async function togglePlugin(name, enabled) {
  try {
    await api('/api/plugins', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ name, enabled }) });
    toast(`插件 ${name} 已${enabled ? '启用' : '停用'}（重启生效）`);
    loadPlugins();
  } catch (e) { toast(e.message); }
}

let cachedBlocklists = [];

async function loadBlocklists() {
  const sel = document.getElementById('blocklistSelect');
  const ta = document.getElementById('blocklistText');
  const btn = document.getElementById('saveBlocklistBtn');
  try {
    const res = await api('/api/blocklists');
    cachedBlocklists = res.blocklists || [];
    if (cachedBlocklists.length === 0) {
      sel.innerHTML = '<option value="">(无词表)</option>';
      ta.value = '';
      btn.disabled = true;
      return;
    }
    btn.disabled = false;
    sel.innerHTML = cachedBlocklists.map(b => `<option value="${esc(b.skill)}">${esc(b.skill)}</option>`).join('');
    onBlocklistChange();
  } catch (e) {}
}

function onBlocklistChange() {
  const skill = document.getElementById('blocklistSelect').value;
  const item = cachedBlocklists.find(b => b.skill === skill);
  document.getElementById('blocklistText').value = item ? (item.content || '') : '';
}

async function saveBlocklist() {
  const skill = document.getElementById('blocklistSelect').value;
  const content = document.getElementById('blocklistText').value;
  if (!skill) return;
  try {
    await api('/api/blocklists', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ skill, content })
    });
    toast(`技能 ${skill} 词表已保存，下一条消息即刻生效`);
    loadBlocklists();
  } catch (e) { toast(e.message); }
}

async function loadAudit() {
  const box = document.getElementById('auditList');
  try {
    const res = await api('/api/audit');
    box.innerHTML = (res.entries || []).map(e => `
      <div class="item mono">
        <span class="badge">${esc(e.status)}</span>
        <strong>${esc(e.tool_name)}</strong> (${e.duration_ms}ms) · ${esc(e.created_at)}
        <div style="color:var(--muted);margin-top:4px;">${esc(e.args_summary)}</div>
      </div>`).join('') || '<div class="item" style="color:var(--muted)">暂无审计记录。</div>';
  } catch (e) {}
}

async function loadSkills() {
  const bar = document.getElementById('skillBar');
  try {
    const res = await api('/api/skills');
    const list = res.skills || [];
    if (list.length === 0) { bar.innerHTML = ''; return; }
    bar.innerHTML = '<span class="mono" style="color:var(--muted);">技能模式:</span>' +
      list.map(sk => {
        const label = (sk.aliases && sk.aliases[0]) ? sk.aliases[0] : sk.name;
        return `<button class="btn secondary" style="padding:4px 9px;font-size:12px;" title="${esc(sk.description || sk.name)}" onclick="triggerQuickCommand('/mode enter ${esc(sk.name)}')">${esc(label)}</button>`;
      }).join('') +
      `<button class="btn secondary" style="padding:4px 9px;font-size:12px;color:var(--muted);" onclick="triggerQuickCommand('/mode exit')">退出模式</button>`;
  } catch (e) {}
}

function triggerQuickCommand(cmd) {
  const inp = document.getElementById('chatInput');
  inp.value = cmd;
  sendChat();
}

function refreshAll() {
  loadStatus();
  loadPrivacy();
  loadSkills();
  selectSession(currentSession);
  loadDocs();
}
refreshAll();
