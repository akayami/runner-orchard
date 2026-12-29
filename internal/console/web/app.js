'use strict';
const $=id=>document.getElementById(id);let current=null;
const el=(tag,text,cls)=>{const n=document.createElement(tag);if(text!==undefined)n.textContent=text;if(cls)n.className=cls;return n;};
const empty=(parent,text)=>parent.append(el('div',text,'empty'));
const gib=n=>Number.isFinite(n)?(n/1073741824).toFixed(1):'—';
const percent=n=>Number.isFinite(n)?n.toFixed(1)+'%':'Unavailable';
const shortVersion=v=>(v||'version unknown').replace(/^(dev\+[0-9a-f]{7})[0-9a-f]+/,'$1');
const age=t=>{const n=Math.max(0,Math.floor((Date.now()-new Date(t))/1000));return n<60?n+'s ago':Math.floor(n/60)+'m ago';};
function metric(card,label,text,value){const row=el('div',undefined,'metric');row.append(el('span',label),el('strong',text));card.append(row);if(Number.isFinite(value)){const bar=el('div',undefined,'bar'),fill=el('span');fill.className=value>85?'hot':'';fill.style.width=Math.max(0,Math.min(100,value))+'%';bar.append(fill);card.append(bar);}}
function render(v){current=v;$('errors').replaceChildren();for(const [name,s]of Object.entries(v.sources)){if(s.stale||s.error)$('errors').append(el('div',name+': '+(s.error||'Data is stale')+(s.updated?' · last success '+age(s.updated):''),'error'));}
 const online=v.runners.filter(r=>r.status==='online'),busy=online.filter(r=>r.busy);$('summary').replaceChildren();for(const [n,label]of [[v.hosts.length,'Reporting hosts'],[online.length,'Online runners'],[busy.length,'Busy runners']]){const c=el('div',undefined,'stat');c.append(el('strong',String(n)),el('span',label));$('summary').append(c);}
 $('hosts').replaceChildren();if(!v.hosts.length)empty($('hosts'),'No host telemetry yet. Start a collector to see CPU, memory and recent history.');
 for(const h of v.hosts){const card=el('article',undefined,'host'),top=el('div',undefined,'host-top'),name=el('button',h.name,'host-name');name.addEventListener('click',()=>history(h));top.append(name,el('span',h.stale?'Stale':'Live','pill '+(h.stale?'stale':'')));card.append(top,el('small',(h.os==='windows'?'Windows':h.os)+(h.os_version?' '+h.os_version:'')+' / '+h.arch+' · '+h.cores+' cores · collector '+shortVersion(h.version),'muted'));
 metric(card,'CPU · interval peak '+percent(h.cpu_peak),percent(h.cpu),h.cpu);metric(card,'Memory',h.memory?gib(h.memory.used)+' / '+gib(h.memory.total)+' GiB':'Unavailable',h.memory&&h.memory.total?h.memory.used/h.memory.total*100:null);metric(card,'Swap / disk free',(h.swap?gib(h.swap.used):'—')+' GiB / '+(h.disk?gib(h.disk.free):'—')+' GiB');
 const p=h.power,w=h.worker;const tags=[w&&!h.stale?w.state.replaceAll('-',' '):'',w&&!h.stale&&w.power_warning?w.power_warning:'',w&&!h.stale&&w.pause_until?'Paused until '+new Date(w.pause_until).toLocaleTimeString():'',p&&p.ac!==undefined?(p.ac?'AC power':'Battery'):'Power unavailable',p&&p.lid_closed!==undefined?(p.lid_closed?'Lid closed':'Lid open'):'',h.drained?'Draining':'',p&&p.healthy===false?'Power supervisor unhealthy':'',h.stale?'Last seen '+age(h.received):'Received '+age(h.received)];card.append(el('div',tags.filter(Boolean).join(' · '),'host-foot'));$('hosts').append(card);}
 renderRunners();$('updated').textContent='Snapshot '+new Date(v.time).toLocaleTimeString();$('connection').textContent='Connected · console '+shortVersion(v.console_version)+' · refreshes every 10s';}
const jobLink=(name,url)=>{const a=el('a',name);try{const u=new URL(url);if(u.protocol==='https:'&&u.hostname==='github.com'){a.href=u.href;a.target='_blank';a.rel='noopener noreferrer';}}catch{}return a;};
const sinceText=t=>{const d=new Date(t);if(isNaN(d))return '';const mins=Math.max(0,Math.floor((Date.now()-d)/60000));return 'since '+d.toTimeString().slice(0,5)+' ('+mins+'m)';};
function stateText(r,state){if(state!=='off-by-gate')return state.replaceAll('-',' ');const h=current.hosts.find(h=>h.id===r.host_id),slots=Object.values(h?.slots?.gate?.slots||{}),own=slots.find(s=>s.runner?.id===r.id),busy=slots.filter(s=>s.state==='busy');if(own?.exclusive&&busy.some(s=>!s.exclusive))return 'off while builds run';if(own&&!own.exclusive&&busy.some(s=>s.exclusive))return 'off while an exclusive job runs';return 'off, waiting for the slot gate';}
function renderRunners(){if(!current)return;const q=$('search').value.toLowerCase(),filter=$('state').value;$('runners').replaceChildren();let count=0;for(const r of current.runners){const state=r.availability || (r.status==='online'?(r.busy?'busy':'idle'):'offline');if(filter!=='all'&&filter!==state)continue;const text=[r.name,r.scope,...r.labels,r.job?[r.job.repository,r.job.name,r.job.branch||''].join(' '):'',r.job_unknown||''].join(' ').toLowerCase();if(!text.includes(q))continue;count++;const tr=el('tr'),name=el('td',r.name);name.append(el('small',r.scope+' #'+r.id));const status=el('td');status.append(el('span',stateText(r,state),'pill '+state));const platform=el('td',r.platform||r.os);platform.append(el('small',r.labels.join(' · ')));const run=el('td');if(r.job){run.append(jobLink(r.job.name,r.job.url));const bits=[r.job.repository];if(r.job.branch)bits.push(r.job.branch);if(r.job.started)bits.push(sinceText(r.job.started));run.append(el('small',bits.join(' · ')));}else if(r.job_unknown){run.append(el('small',r.job_unknown==='pending'?'busy, job not known yet':'busy, repository not watched'));}const h=current.hosts.find(h=>h.id===r.host_id);tr.append(name,status,platform,run,el('td',h?h.name+(h.stale?' (stale)':''):(r.set_host||'Telemetry unavailable')));$('runners').append(tr);}if(!count){const tr=el('tr'),td=el('td','No matching runners.');td.colSpan=5;tr.append(td);$('runners').append(tr);}}
async function history(h){$('detail-title').textContent=h.name+' · recent CPU';$('detail-body').replaceChildren(el('p','Loading…'));$('detail').showModal();try{const res=await fetch('/api/history/'+encodeURIComponent(h.id)+'?minutes=120');if(!res.ok)throw Error('History unavailable');const data=await res.json();const points=data.points.filter(p=>Number.isFinite(p.cpu));$('detail-body').replaceChildren();if(points.length<2){empty($('detail-body'),'Collect at least two reports to display CPU history.');return;}const ns='http://www.w3.org/2000/svg',svg=document.createElementNS(ns,'svg');svg.setAttribute('viewBox','0 0 800 200');svg.setAttribute('role','img');svg.setAttribute('aria-label','Whole-host CPU percentage, 0 to 100%, across the last two hours');const line=document.createElementNS(ns,'polyline');const start=new Date(points[0].time).getTime(),span=Math.max(1,new Date(points.at(-1).time)-start);line.setAttribute('points',points.map(p=>((new Date(p.time)-start)/span*780+10)+','+(190-p.cpu*1.8)).join(' '));line.setAttribute('fill','none');line.setAttribute('stroke','#2c684e');line.setAttribute('stroke-width','2');svg.append(line);$('detail-body').append(svg,el('p',points.length+' reports · '+new Date(points[0].time).toLocaleTimeString()+' – '+new Date(points.at(-1).time).toLocaleTimeString()+' · 0–100% CPU'));}catch(e){$('detail-body').replaceChildren(el('p',e.message));}}
async function refresh(){try{const r=await fetch('/api/state');if(!r.ok)throw Error('HTTP '+r.status);render(await r.json());}catch(e){$('connection').textContent='Disconnected · displayed values may be stale';$('errors').replaceChildren(el('div','Console unavailable: '+e.message,'error'));}}
$('search').addEventListener('input',renderRunners);$('state').addEventListener('change',renderRunners);$('close-detail').addEventListener('click',()=>$('detail').close());refresh();setInterval(refresh,10000);

async function refreshEnrollment(){
 try{const r=await fetch('/api/enrollment');if(!r.ok)return;const data=await r.json();const section=$('enrollment');section.hidden=!data.enabled;if(!data.enabled)return;document.querySelector('.meta .pill').textContent='Monitoring + setup';
 if(section.contains(document.activeElement))return;
 const parent=$('enrollment-requests');parent.replaceChildren();if(!data.requests.length){empty(parent,'No machines awaiting setup.');return;}
 for(const request of data.requests){const card=el('article',undefined,'host');card.append(el('strong',request.name+' · '+(request.os==='win'?'Windows':'macOS')+' '+request.architecture),el('p','Request code: '+request.id),el('small','Expires 10 minutes after '+new Date(request.created).toLocaleTimeString()));
 if(request.status!=='pending'){card.append(el('p',request.status+(request.error?' · '+request.error:'')));parent.append(card);continue;}
 const name=el('input');name.value=request.name;name.setAttribute('aria-label','Runner name');name.maxLength=64;const profile=el('select');profile.setAttribute('aria-label','Provisioning profile');for(const p of data.profiles.filter(p=>(p.os||'osx')===(request.os||'osx'))){const opt=el('option',p.id+' · '+p.organization+' / '+p.runner_group+' · '+p.labels.join(', '));opt.value=p.id;profile.append(opt);}
 const button=el('button','Approve setup');button.disabled=profile.options.length===0;if(button.disabled)card.append(el('p','No matching provisioning profile is configured.'));button.addEventListener('click',async()=>{button.disabled=true;try{const response=await fetch('/api/enrollment/'+request.id+'/approve',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({profile:profile.value,name:name.value})});if(!response.ok)throw Error(await response.text());button.textContent='Approved · installer will continue';}catch(e){button.disabled=false;button.textContent='Retry approval';card.append(el('p',e.message));}});const form=el('div',undefined,'filters');form.append(name,profile,button);card.append(form);parent.append(card);}
 }catch{/* Fleet monitoring remains available if setup discovery fails. */}}
refreshEnrollment();setInterval(refreshEnrollment,10000);

// The Dispatch view: tiers, queue and recent jobs of the on-demand dispatcher.
const STALE_QUEUE=180,STALE_WATCH=1800;
const span=n=>{if(!Number.isFinite(n))return '—';n=Math.max(0,Math.round(n));return n<60?n+'s':n<3600?Math.floor(n/60)+'m '+n%60+'s':Math.floor(n/3600)+'h '+Math.floor(n%3600/60)+'m';};
const between=(from,to)=>(new Date(to)-new Date(from))/1000;
const cell=(text,label)=>{const td=el('td',text);if(label)td.dataset.label=label;return td;};
const noRows=(body,text,columns)=>{const tr=el('tr'),td=el('td',text);td.colSpan=columns;tr.append(td);body.append(tr);};
function jobCell(job){const td=el('td');td.append(jobLink(job.name,job.url));if(job.title)td.append(el('small',job.title,'job-title'));td.append(el('small',job.repository+(job.confirmed===false?' · job not confirmed':'')));return td;}
// A job no poll saw is looked up for a few minutes after its runner ended.
const checking=(e,now)=>between(e.ended,now)<300;
function pastJobCell(e,now){if(e.confirmed||e.state!=='done')return jobCell(e);const td=el('td',checking(e,now)?'Job not known yet':'Unknown job');td.append(el('small',e.repository+' · runner started for "'+e.name+'"'));return td;}
const usd=n=>Number.isFinite(n)?'$'+n.toFixed(2):'—';
const words=n=>n<60?n+' seconds':n===60?'1 minute':n%60?span(n):n/60+' minutes';
const count=(n,one)=>n+' '+one+(n===1?'':'s');
// Tiers contain machines, machines contain workers (slots). Each card has its own id.
const cardId=(...parts)=>parts.join(':'); // no name has a colon
function whenUsed(tier,first){const after=words(tier.overflow_delay_seconds||0);
 if(tier.only_without)return 'Only while '+tier.only_without+' is used up, cannot be used or is off. Jobs '+tier.only_without+' does not serve come here'+(tier.overflow_delay_seconds?' after '+after:'')+'.';
 if(first)return 'Used first.';
 return tier.overflow_delay_seconds?'After '+after+' while suitable earlier machines are busy, sooner when they are away.':'Used when no suitable earlier worker is free.';}
// The amounts are the list price of free minutes. "Billed" is real money, for minutes only.
const billed=v=>Number.isFinite(v.billed_usd)?(v.billed_usd<.005?'(nothing billed)':'('+usd(v.billed_usd)+' billed)'):'';
function whoUsed(h){const key=cardId('usage',h.name),box=el('details',undefined,'usage'),sum=el('summary','Who used them this month'),dl=el('dl',undefined,'label-list');box.id=key;sum.id=key+':summary';
 for(const r of h.hosted.repositories){if(!(r.minutes>0))continue;const row=el('div');row.append(el('dt',r.name),el('dd',Math.round(r.minutes)+' min · '+usd(r.month_usd)+(r.day_usd>=.005?' · today '+usd(r.day_usd):'')+(r.public?' · public repository, uses no free minutes, not counted':'')));dl.append(row);}
 box.append(sum,dl);return box;}
function meter(label,used,limit,note){const box=el('div',undefined,'budget'),bar=el('div',undefined,'bar'),fill=el('span');const share=Math.max(0,Math.min(100,used/limit*100));fill.style.width=share+'%';if(share>85)fill.className='hot';bar.append(fill);box.append(el('span',label+' '+usd(used)+' of '+usd(limit)+(note?' '+note:'')),bar);return box;}
function machineState(h,d){const count=state=>h.slots.filter(s=>s.state===state).length,busy=count('busy'),starting=count('starting');
 if(!h.ready){const reasons=[...new Set(h.slots.filter(s=>s.state==='unavailable').map(s=>s.reason))];
  if(h.hosted)return ['unavailable',h.hosted.state,h.hosted.reason||''];
  if(!h.seen||between(h.seen,d.now)>45)return ['unavailable','not connected',h.seen?'':'never connected'];
  return ['unavailable','not taking jobs',reasons.join('; ')||'desktop in use or drained'];}
 if(busy||starting)return ['busy',busy===h.slots.length?'busy':[busy?busy+' of '+h.slots.length+' busy':'',starting?starting+' starting':''].filter(Boolean).join(', '),''];
 return h.slots.length&&!count('free')?['unavailable',h.slots.every(s=>s.reason==='slot in use by something else')?'in use elsewhere':'no free worker','']:['free','ready',''];}
const labelNotes=d=>{const notes=new Map(Object.entries(d.label_notes||{}));return {get:label=>notes.get(label.toLowerCase())};};
function workerCard(h,s,d){const key=cardId('worker',h.name,s.name),card=el('li',undefined,'worker worker-'+s.state),head=el('div',undefined,'card-head');card.id=key;
 head.append(el('h5',s.name),el('span',s.state,'pill slot-'+s.state));card.append(head);
 if(s.job){const e=s.job;const p=el('p',undefined,'worker-job'),link=jobLink(e.name,e.url);link.id=key+':job:'+e.id;p.append(link);card.append(p);if(e.title)card.append(el('small',e.title,'job-title'));card.append(el('small',[e.repository,s.state==='busy'&&e.started?'running '+span(between(e.started,d.now)):'',s.state==='busy'&&!e.confirmed?'job not confirmed':''].filter(Boolean).join(' · ')));}
 else if(s.reason&&s.reason!=='agent not connected'&&!(h.hosted&&s.reason.startsWith(h.hosted.state+':')))card.append(el('small',s.reason,'reason'));
 const notes=labelNotes(d),labels=[...(s.labels||[])].sort((a,b)=>!notes.get(a)-!notes.get(b));
 if(labels.length){const box=el('details',undefined,'labels'),sum=el('summary');box.id=key+':labels';sum.id=key+':summary';const known=labels.filter(l=>notes.get(l));
  if(known.length)for(const l of known){const chip=el('span',l,'chip');chip.title=notes.get(l);sum.append(chip,' ');}else sum.append('Labels');
  sum.setAttribute('aria-label','Labels of '+s.name+(known.length?': '+known.join(', '):''));box.append(sum,labelList(labels,notes));card.append(box);}
 return card;}
// Labels with the same text share a row; those without one share the last.
function labelList(labels,notes){const groups=new Map();for(const l of labels){const text=notes.get(l)||'';if(!groups.has(text))groups.set(text,[]);groups.get(text).push(l);}
 const dl=el('dl',undefined,'label-list');for(const [text,names]of [...groups].sort((a,b)=>!a[0]-!b[0]||a[1].length-b[1].length)){const row=el('div');const dt=el('dt');names.forEach((name,i)=>dt.append(el('span',name+(i<names.length-1?',':'')),' '));row.append(dt);if(text)row.append(el('dd',text));dl.append(row);}return dl;}
function machineCard(h,d){const card=el('article',undefined,'machine'),head=el('div',undefined,'card-head'),[look,word,why]=machineState(h,d);card.id=cardId('machine',h.name);card.dataset.machine=h.name;
 const free=h.slots.filter(s=>s.state==='free').length,title=el('h4',h.name);title.id=card.id+':name';card.setAttribute('aria-labelledby',title.id);
 head.append(title,el('span',word,'pill slot-'+look),el('small',[why,free+' of '+count(h.slots.length,'worker')+' free',h.kind==='kubernetes'?'Kubernetes':h.kind==='github'?(h.hosted&&h.hosted.usage_read?'usage read '+span(between(h.hosted.usage_read,d.now))+' ago':'GitHub'):h.seen?'last seen '+span(between(h.seen,d.now))+' ago':''].filter(Boolean).join(' · ')));
 const list=el('ul',undefined,'workers');for(const s of h.slots)list.append(workerCard(h,s,d));card.append(head,list);return card;}
function tierCard(tier,i,hosts,d){const box=el('section',undefined,'tier'),head=el('div',undefined,'card-head'),title=el('h3',(i+1)+'. '+tier.name);box.id=cardId('tier',tier.name);title.id=box.id+':name';box.setAttribute('aria-labelledby',title.id);head.append(title,el('small',whenUsed(tier,i===0)));box.append(head);
 const machines=el('div',undefined,'machines');for(const name of tier.hosts){const h=hosts.get(name);if(!h)continue;if(h.hosted&&h.hosted.month_limit_usd){const money=el('div',undefined,'budgets');if(h.hosted.usage_read)money.append(meter('Free minutes used today:',h.hosted.day_usd,h.hosted.day_limit_usd),meter('Free minutes used this month:',h.hosted.month_usd,h.hosted.month_limit_usd,billed(h.hosted)));else money.append(el('span','Free minutes used: not known yet, limits '+usd(h.hosted.day_limit_usd)+' a day and '+usd(h.hosted.month_limit_usd)+' a month'));head.append(money);if((h.hosted.repositories||[]).length)box.append(whoUsed(h));}machines.append(machineCard(h,d));}
 box.append(machines);return box;}
const when=t=>{const x=new Date(t);return isNaN(x)?'—':x.toLocaleString([],{month:'short',day:'numeric',hour:'2-digit',minute:'2-digit'});};
function renderStrays(w){const list=w&&w.strays||[],body=$('strays');$('strays-section').hidden=!list.length;body.replaceChildren();
 for(const s of list){const key=cardId('stray',s.repository,s.workflow,s.event||''),tr=el('tr'),name=el('td',s.workflow),job=cell(undefined,'Job'),last=cell(undefined,'Last run'),first=jobLink(s.job,s.url),link=jobLink(when(s.last),s.last_url);first.id=key+':first';link.id=key+':last';
  name.append(el('small',s.repository+(s.event?' · '+s.event.replaceAll('_',' '):'')));job.append(first);last.append(link,el('small',count(s.runs,'run')));tr.append(name,job,cell(s.machine||'—','Asked for'),cell(when(s.first),'First seen'),last);body.append(tr);}}
function renderDispatch(d){const hosts=new Map(d.plan_hosts.map(h=>[h.name,h]));
 // The cards are built anew every time: keep what is folded out and the focus.
 const open=[...document.querySelectorAll('#tiers details[open]')].map(n=>n.id),focus=$('dispatch-view').contains(document.activeElement)?document.activeElement.id:'';
 $('tiers').replaceChildren(...d.tiers.map((tier,i)=>tierCard(tier,i,hosts,d)));
 for(const id of open)if($(id))$(id).open=true;
 renderStrays(d.watch);
 const notes=labelNotes(d),names=[...new Set(d.plan_hosts.flatMap(h=>h.slots.flatMap(s=>s.labels||[])))].sort((a,b)=>!notes.get(a)-!notes.get(b)||a.localeCompare(b));
 $('legend').hidden=!names.length;$('legend-list').replaceChildren(labelList(names,notes));
 const alert=$('queue-alert');if(focus==='queue-alert'&&!d.queued_total)$('queue-title').focus();alert.hidden=!d.queued_total;alert.textContent=count(d.queued_total,'job')+' waiting ↓';$('queue-section').classList.toggle('has-queue',d.queued_total>0);
 const queued=$('queued');queued.replaceChildren();for(const j of d.queued_jobs){const tr=el('tr'),job=jobCell(j);job.firstChild.id='queued:'+j.id;if(j.reason)job.append(el('small',j.reason,'reason'));tr.append(job,cell((j.labels||[]).join(' · '),'Labels'),cell(span(between(j.since,d.now)),'Waiting'));queued.append(tr);}
 if(!d.queued_jobs.length)noRows(queued,d.queue_observed?'No queued jobs.':'The queue has not been read yet.',3);
 $('queue-note').textContent=d.queued_total>d.queued_jobs.length?'Showing '+d.queued_jobs.length+' of '+d.queued_total:d.queued_total+' waiting';
 const history=$('history');history.replaceChildren();for(const e of d.history){const tr=el('tr'),result=el('td'),word=e.conclusion||(e.state!=='done'?e.state:checking(e,d.now)?'checking result':'result unknown');result.dataset.label='Result';result.append(el('span',word.replaceAll('_',' '),'pill '+(word==='success'?'':word==='failure'||word==='failed'?'offline':'unknown')));if(e.reason)result.append(el('small',e.reason));
 const past=pastJobCell(e,d.now),link=past.querySelector('a');if(link)link.id='history:'+e.id;tr.append(past,cell(e.host+' / '+e.slot,'Ran on'),cell(span(e.wait_seconds),'Waited'),cell(span(e.duration_seconds),'Duration'),result);history.append(tr);}
 if(!d.history.length)noRows(history,'No finished jobs yet.',5);
 // A focused item that is gone hands the focus to its worker or its section.
 if(focus&&document.activeElement===document.body){const next=$(focus)||(focus.startsWith('worker:')?$(focus.split(':').slice(0,3).join(':')+':summary')||$('tiers-title'):$(focus.startsWith('history:')?'history-title':focus.startsWith('stray:')?'tiers-title':'queue-title'));if(next)next.focus({preventScroll:next.id===focus});}}
function dispatchProblems(d,error){const list=error?[error]:[];if(d){if(!d.queue_observed)list.push('The dispatcher has not read the queue yet.');else if(between(d.queue_observed,d.now)>STALE_QUEUE)list.push('Queue data is old: last read '+span(between(d.queue_observed,d.now))+' ago.');for(const [repo,text]of Object.entries(d.queue_errors||{}))list.push(repo+': '+text);for(const u of d.watch&&d.watch.unserved||[])list.push('"'+u.job+'" waits since '+when(u.since)+' in '+u.repository+', which Orchard does not serve. No runner will take it.');if(d.watch&&(d.watch.error||!d.watch.ok||between(d.watch.ok,d.now)>STALE_WATCH))list.push('Jobs on GitHub\'s machines: last complete look '+(d.watch.ok?span(between(d.watch.ok,d.now))+' ago':'never')+(d.watch.error?'. '+d.watch.error:''));}
 // Only a changed message is announced again.
 if([...$('dispatch-errors').children].map(n=>n.textContent).join('\n')!==list.join('\n'))$('dispatch-errors').replaceChildren(...list.map(t=>el('div',t,'error')));}
let dispatchData=null;
async function refreshDispatch(){
 try{const r=await fetch('/api/dispatch');if(!r.ok)throw Error('HTTP '+r.status);const v=await r.json();$('views').hidden=!v.configured;if(!v.configured){showView();return;}
 if(v.data){dispatchData=v.data;renderDispatch(v.data);}
 dispatchProblems(v.data,v.error&&v.error+(dispatchData?' Showing data from '+new Date(dispatchData.now).toLocaleTimeString()+'.':''));}
 catch(e){if(!$('views').hidden)dispatchProblems(null,'Console unavailable: '+e.message+'. Displayed values may be old.');}
 showView();}
$('queue-alert').addEventListener('click',()=>{$('queue-section').scrollIntoView();$('queue-title').focus({preventScroll:true});});
function showView(){const on=location.hash==='#dispatch'&&!$('views').hidden;$('dispatch-view').hidden=!on;$('fleet-view').hidden=on;document.body.classList.toggle('wide',on);for(const a of $('views').children){if(a.hash===(on?'#dispatch':'#fleet'))a.setAttribute('aria-current','page');else a.removeAttribute('aria-current');}}
addEventListener('hashchange',showView);refreshDispatch();setInterval(refreshDispatch,10000);
