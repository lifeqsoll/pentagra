const layers = [
  ['domain'], ['subdomain'], ['host','server','ip','ip_address'],
  ['service','port','certificate'], ['finding'], ['evidence','note']
];

export function topology(nodes, edges, query='', type='') {
  const search = query.trim().toLowerCase();
  const matches = new Set(nodes.filter(n => (!type || n.type === type) &&
    String(n.label).toLowerCase().includes(search)).map(n=>n.id));
  const visible = new Set([...matches].slice(0,120));
  let limited = matches.size > visible.size;
  const ids = new Set(nodes.map(n=>n.id));
  const links = edges.filter(({source,target}) => {
    if (!ids.has(source) || !ids.has(target) || source === target) return false;
    if (!matches.has(source) && !matches.has(target)) return false;
    if (!visible.has(source) || !visible.has(target)) {
      if (visible.size >= 120) { limited=true; return false; }
      visible.add(source); visible.add(target);
    }
    return visible.has(source) && visible.has(target);
  });
  const columns = layers.map(()=>[]);
  for (const n of nodes) {
    if (!visible.has(n.id)) continue;
    const rank = layers.findIndex(group=>group.includes(n.type));
    columns[rank < 0 ? 2 : rank].push(n);
  }
  return {columns:columns.filter(c=>c.length),edges:links,matches,limited};
}

const paths = {
  overview:'M3 3h7v7H3z M14 3h7v7h-7z M3 14h7v7H3z M14 14h7v7h-7z',
  infrastructure:'M9 2h6v6H9z M2 16h6v6H2z M16 16h6v6h-6z M12 8v4M5 16v-4h14v4',
  graph:'M8 6a3 3 0 1 1-6 0 3 3 0 0 1 6 0M22 10a3 3 0 1 1-6 0 3 3 0 0 1 6 0M11 19a3 3 0 1 1-6 0 3 3 0 0 1 6 0M8 7l8 2m-10 0 2 7m3 1 6-5',
  findings:'M12 3 2 21h20L12 3z M12 10v4m0 3v.2',
  timeline:'M3 12a9 9 0 1 0 2-6L3 8m0-5v5h5m4-1v6l4 2',
  evidence:'M3 5h7l2 3h9v12H3z',
  notes:'M4 3h16v13l-5 5H4z M14 21v-6h6M8 8h8m-8 4h4',
  reports:'M5 2h10l4 4v16H5z M9 17v-4m3 4V8m3 9v-6',
  scans:'M3 8V3h5m8 0h5v5M3 16v5h5m8 0h5v-5M2 12h20',
  domain:'M22 12a10 10 0 1 1-20 0 10 10 0 0 1 20 0M2 12h20M12 2q-9 10 0 20 9-10 0-20',
  host:'M3 3h18v7H3z M3 14h18v7H3z M7 6.5h1m-1 11h1',
  service:'M12 2 2 7l10 5 10-5z M2 12l10 5 10-5M2 17l10 5 10-5',
  fit:'M3 9V3h6m6 0h6v6M3 15v6h6m6 0h6v-6',
  export:'M12 2v13m-5-5 5 5 5-5M3 15v6h18v-6',
  search:'M17 10a7 7 0 1 1-14 0 7 7 0 0 1 14 0m-2 5 6 6',
  refresh:'M20 10a8 8 0 1 0 0 5M20 4v6h-6'
};
const ns='http://www.w3.org/2000/svg';
export function icon(name) {
  const svg=document.createElementNS(ns,'svg');
  svg.setAttribute('viewBox','0 0 24 24');
  svg.setAttribute('aria-hidden','true');
  svg.setAttribute('class','glyph');
  const path=document.createElementNS(ns,'path');
  path.setAttribute('d',paths[name] || paths.host);
  svg.append(path);
  return svg;
}

export function mountMap(root,nodes,edges,{download,openGraph,truncated}) {
  root.innerHTML=`
    <div class="map-tools">
      <label class="lookup">${icon('search').outerHTML}<input type="search" placeholder="Search nodes" aria-label="Search nodes"></label>
      <select aria-label="Node type"><option value="">All types</option></select>
      <button class="button quiet reset">Reset</button>
      <button class="button quiet save">${icon('export').outerHTML}Export JSON</button>
    </div>
    <div class="atlas"><div class="viewport"><div class="plane"></div></div>
      <div class="zoom"><button aria-label="Zoom out">−</button><button aria-label="Fit map">${icon('fit').outerHTML}</button><button aria-label="Zoom in">+</button></div>
      <aside class="inspect" hidden></aside>
    </div>
    <div class="map-footer"><span role="status"></span></div>`;
  const get=s=>root.querySelector(s);
  const search=get('input'), filter=get('select'), plane=get('.plane'), viewport=get('.viewport'), panel=get('.inspect');
  const byID=new Map(nodes.map(n=>[n.id,n]));
  for(const type of new Set(nodes.map(n=>n.type))) filter.add(new Option(type.replaceAll('_',' '),type));
  function append(parent,tag,text) {
    const el=document.createElement(tag); el.textContent=text; parent.append(el); return el;
  }
  let scale=1,selected,shown,points,buttons;
  function zoom(value) {
    const x=(viewport.scrollLeft+viewport.clientWidth/2)/scale;
    const y=(viewport.scrollTop+viewport.clientHeight/2)/scale;
    scale=Math.max(.15,Math.min(2,value));
    plane.style.zoom=scale;
    viewport.scrollTo(x*scale-viewport.clientWidth/2,y*scale-viewport.clientHeight/2);
  }
  function fit() {
    if (!shown.columns.length) return;
    zoom(Math.min(1,viewport.clientWidth/parseFloat(plane.style.width),viewport.clientHeight/parseFloat(plane.style.height)));
    viewport.scrollTo(0,0);
  }
  const [minus,reset,plus]=root.querySelectorAll('.zoom button');
  minus.onclick=()=>zoom(scale/1.2); plus.onclick=()=>zoom(scale*1.2); reset.onclick=fit;
  function highlight(id) {
    const active=new Set([id]);
    for(const {source,target,line} of points) {
      const connected=source===id || target===id;
      line.classList.toggle('connected',connected);
      if(connected){active.add(source);active.add(target);}
    }
    for(const [key,btn] of buttons) {
      btn.classList.toggle('dim',Boolean(id)&&!active.has(key));
      btn.classList.toggle('selected',key===id);
    }
  }
  function close() {
    panel.hidden=true; highlight(null);
    buttons.get(selected)?.focus(); selected=null;
  }
  function inspect(id) {
    selected=id; highlight(id);
    const n=byID.get(id);
    panel.hidden=false; panel.replaceChildren();
    const dismiss=append(panel,'button','×'); dismiss.ariaLabel='Close details'; dismiss.onclick=close;
    append(panel,'small',n.type);
    append(panel,'h2',n.label);
    for(const value of [n.severity,n.metadata?.rationale,n.metadata?.description,n.metadata?.remediation,n.source_tool]) {
      if(value) append(panel,'p',value);
    }
    const related=edges.filter(e=>(e.source===id||e.target===id)&&byID.has(e.source)&&byID.has(e.target));
    append(panel,'h3',`Connections (${related.length})`);
    for(const e of related.slice(0,100)) {
      const other=byID.get(e.source===id?e.target:e.source);
      const btn=append(panel,'button',other.label);
      append(btn,'small',e.type.replaceAll('_',' '));
      btn.onclick=()=>inspect(other.id);
    }
    dismiss.focus({preventScroll:true});
  }
  root.onkeydown=e=>{if(e.key==='Escape'&&!panel.hidden)close();};
  function render() {
    selected=null; panel.hidden=true; plane.replaceChildren(); plane.removeAttribute('style'); scale=1;
    viewport.scrollTo(0,0);
    shown=topology(nodes,edges,search.value,filter.value);
    const {columns,edges:links}=shown;
    const count=columns.flat().length;
    get('[role=status]').textContent=`${count} nodes  ·  ${links.length} links${shown.limited||truncated?'  ·  Partial map. Narrow your search.':''}`;
    get('.save').disabled=!count;
    get('.zoom').hidden=!count;
    if(!count){append(plane,'p',nodes.length?'No matching nodes.':'No infrastructure recorded.');return;}
    const width=Math.max(viewport.clientWidth,columns.length*210);
    const height=Math.max(viewport.clientHeight,Math.max(...columns.map(c=>c.length))*100+42);
    plane.style.width=width+'px'; plane.style.height=height+'px';
    const svg=document.createElementNS(ns,'svg'); plane.append(svg);
    const pos=new Map(); buttons=new Map(); points=[];
    columns.forEach((column,i)=>column.forEach((n,j)=>{
      const x=width*(i+.5)/columns.length, y=height*(j+1)/(column.length+1);
      pos.set(n.id,{x,y});
      const btn=append(plane,'button',''); buttons.set(n.id,btn);
      const kind=({subdomain:'domain',finding:'findings',port:'service'})[n.type]||n.type;
      btn.className='entity '+kind; btn.style.left=x+'px';btn.style.top=y+'px';
      btn.append(icon(kind)); const body=append(btn,'span','');
      append(body,'small',n.type.replaceAll('_',' ')); append(body,'strong',n.label);
      btn.title=n.label;btn.onclick=()=>inspect(n.id);
      btn.onmouseenter=()=>highlight(n.id);btn.onmouseleave=()=>highlight(selected);
      btn.onfocus=()=>highlight(n.id);btn.onblur=()=>highlight(selected);
    }));
    for(const {source,target} of links) {
      const a=pos.get(source),b=pos.get(target);
      const mid=a.x===b.x?a.x+122:(a.x+b.x)/2;
      const line=document.createElementNS(ns,'path');
      line.setAttribute('d',`M${a.x},${a.y} C${mid},${a.y} ${mid},${b.y} ${b.x},${b.y}`);
      svg.append(line);points.push({source,target,line});
    }
    zoom(Math.max(.86,Math.min(1,viewport.clientWidth/width)));
    viewport.scrollTo(0,0);
  }
  get('.reset').onclick=()=>{search.value=filter.value='';render();search.focus();};
  search.oninput=filter.onchange=render;
  get('.save').onclick=()=>download({nodes:shown.columns.flat(),edges:shown.edges});
  if(openGraph)append(get('.map-footer'),'button','Open knowledge graph').onclick=openGraph;
  render();
  let lastWidth=viewport.clientWidth, lastHeight=viewport.clientHeight;
  const observer=new ResizeObserver(()=>{
    if(!viewport.isConnected) return observer.disconnect();
    if(!viewport.clientWidth || (lastWidth===viewport.clientWidth && lastHeight===viewport.clientHeight)) return;
    lastWidth=viewport.clientWidth;
    lastHeight=viewport.clientHeight;
    const id=selected;
    render();
    if(id) inspect(id);
  });
  observer.observe(viewport);
  return ()=>observer.disconnect();
}
