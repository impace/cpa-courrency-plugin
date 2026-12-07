// Embedded in the authenticated usage page. No keys or exports are persisted.
const CPADiagnostics = function({api, readKey}) {
  const panel=document.getElementById('diagnostics-panel'),select=document.getElementById('diagnostics-focus');
  const status=document.getElementById('diagnostics-status');
  const buttons=Object.fromEntries(['start','stop','export','clear','refresh'].map(name=>[name,document.getElementById('diagnostics-'+name)]));
  let current=null,pending=null,timer=null,generation=0,signature='',downloadURL=null;
  function controls() {
    const running=!!current?.enabled,authenticated=!!readKey();
    select.disabled=!!pending||running||!authenticated;
    buttons.start.disabled=!!pending||running||!select.value||!authenticated;
    buttons.stop.disabled=!!pending||!running||!authenticated;
    buttons.export.disabled=!!pending||!current?.stored_events||!authenticated;
    buttons.clear.disabled=!!pending||!current?.started_at||!authenticated;
    buttons.refresh.disabled=!!pending||!authenticated;
  }
  function render(data) {
    current=data;
    const reasons={manual:'已手动停止',expired:'已到 5 分钟，自动停止',configuration_changed:'运行配置已变化，诊断已停止',plugin_stopping:'插件正在停止'};
    const text=data.enabled?'诊断正在记录':reasons[data.stop_reason]||'诊断未开启';
    status.textContent=text+'；已记录 '+(data.total_events||0)+' 条，保留 '+(data.stored_events||0)+' 条，覆盖 '+(data.overwritten_events||0)+' 条。'
      +(data.scheduler_policy==='priority_failover_round_robin_v3'?' 调度策略：同组轮询，满额尝试宿主提供的低优先级候选，全部满额时短暂等待。':data.scheduler_policy==='priority_aware_round_robin_v2'?' 调度策略：保留宿主优先级，同组未满账号持续轮询。':data.scheduler_policy==='priority_aware_mixed_round_robin_v1'?' 调度策略：保留宿主优先级，同组混合池轮询。':'')
      +(data.focus?.account_ref?' 目标匿名编号：'+data.focus.account_ref+'（上限 '+data.focus.limit+'）。':'')
      +(data.scheduler_events?' 调度 '+data.scheduler_events+' 次，目标在候选池 '+data.focus_present_events+' 次、不在 '+data.focus_absent_events+' 次，插件选中目标 '+data.focus_selected_events+' 次。':'')
      +(data.started_at?' 再次开始会清除上一轮记录。':'');
    controls();
  }
  async function request(action) {
    if(pending)return;
    clearTimeout(timer);timer=null;
    const key=readKey();
    if(!key){status.textContent='请先到账号并发配置页设置管理认证。';controls();return}
    const controller=new AbortController(),version=generation;
    pending=controller;controls();
    const timeout=setTimeout(()=>controller.abort(),10000);let retry=true,message='诊断操作失败，请刷新状态。';
    try {
      const init={method:'GET',credentials:'same-origin',cache:'no-store',redirect:'error',signal:controller.signal,headers:{'X-Management-Key':key}};
      if(['start','stop','clear'].includes(action)) {
        init.method='POST';init.headers['Content-Type']='application/json';
        init.body=JSON.stringify(action==='start'?{action,focus_auth_id:select.value}:{action});
      }
      const response=await fetch(CPAAuth.url(api+(action==='export'?'/export':'')),init);
      if(version!==generation)return;
      if(response.status===401||response.status===403){retry=false;message='管理认证失败，请到账号并发配置页重新设置。';throw new Error('authentication')}
      if(!response.ok){message='诊断操作未确认（HTTP '+response.status+'）；请刷新状态后再试。';throw new Error('http')}
      const data=await response.json();if(version!==generation)return;
      render(data);
      if(action==='export') {
        if(downloadURL)URL.revokeObjectURL(downloadURL);
        downloadURL=URL.createObjectURL(new Blob([JSON.stringify(data,null,2)+'\n'],{type:'application/json'}));
        const link=document.createElement('a');link.href=downloadURL;link.download='cpa-scheduler-diagnostics.json';link.click();
        URL.revokeObjectURL(downloadURL);downloadURL=null;
      }
    } catch(error) {
      if(version===generation)status.textContent=controller.signal.aborted?'诊断请求超时，操作结果尚未确认，请刷新状态；不会自动重试开启。':message;
    } finally {
      clearTimeout(timeout);
      if(version===generation){pending=null;controls();if(retry&&panel.open)timer=setTimeout(()=>request('refresh'),5000)}
    }
  }
  panel.addEventListener('toggle',()=>{clearTimeout(timer);timer=null;if(panel.open)request('refresh')});
  for(const name of Object.keys(buttons))buttons[name].onclick=()=>request(name);
  select.addEventListener('change',controls);
  globalThis.addEventListener('pagehide',()=>{
    generation++;clearTimeout(timer);timer=null;if(pending)pending.abort();pending=null;current=null;
    if(downloadURL)URL.revokeObjectURL(downloadURL);downloadURL=null;select.replaceChildren();signature='';controls();
  });
  controls();
  return {accounts(values,labels) {
    const rows=(values||[]).filter(a=>typeof a.auth_id==='string'&&a.auth_id);
    const next=JSON.stringify(rows.map(a=>[a.auth_id,a.limit,labels.get(a.auth_id)||a.label]));
    if(next===signature)return;
    signature=next;const selected=select.value;select.replaceChildren();
    for(const a of rows){const option=document.createElement('option');option.value=a.auth_id;option.textContent=(labels.get(a.auth_id)||a.label||a.auth_id)+' · 上限 '+a.limit;select.append(option)}
    if(rows.some(a=>a.auth_id===selected))select.value=selected;
    controls();
  }};
};
