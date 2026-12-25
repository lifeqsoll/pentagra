export function createSample() {
  const nodes=[], edges=[];
  const date='2026-04-15T10:30:00Z';
  function entity(id,type,label,parents=[],relation='contains',metadata={}) {
    nodes.push({id,type,label,metadata});
    for(const source of parents) edges.push({id:source+'-'+id,source,target:id,type:relation});
  }
  entity('root','domain','orbit.example',[],'',{description:'Orbit engineering workspace'});
  for(const name of ['app','api','docs']) entity(name,'subdomain',name+'.orbit.example',['root']);
  for(const [i,parents] of [['10',['app']],['20',['app','api']],['30',['api']],['40',['docs']]]) {
    entity(i,'host','192.0.2.'+i,parents,'resolves_to');
  }
  entity('web','service','Web frontend',['10','20'],'hosts');
  entity('gateway','service','API gateway',['20','30'],'hosts');
  entity('worker','service','Job processor',['30'],'hosts');
  entity('docs-site','service','Documentation',['40'],'hosts');
  const records=[
    ['web','Review overdue','medium','The frontend review was due on April 10.','Schedule a review with the web team.','Review calendar'],
    ['gateway','Owner missing','high','The gateway has no assigned owner.','Assign a team in the service catalog.','Service catalog'],
    ['worker','Stale runbook','low','The runbook lists a retired queue.','Update the queue name in the runbook.','Runbook revision'],
    ['docs-site','Archive pending','info','An older guide is still listed in the index.','Move the old guide to the archive.','Content index']
  ];
  const evidence={};
  for(const [id,label,severity,rationale,remediation,source] of records) {
    const key='record-'+id;
    entity('issue-'+id,'finding',label,[id],'has_finding',{rationale,remediation,evidence_ids:[key],classification:'Operations',confidence_class:'confirmed',verification_status:'reviewed'});
    Object.assign(nodes.at(-1),{severity,status:'open'});
    evidence[key]={kind:source,source_tool:'Inventory review',created_at:date,content:rationale};
    entity(key,'evidence',source,['issue-'+id],'documented_by',{source_tool:'Inventory review',description:rationale});
  }
  const count=type=>nodes.filter(n=>n.type===type).length;
  const overview={assets:nodes.length,domains:count('domain')+count('subdomain'),hosts:count('host'),services:count('service'),findings:count('finding'),
    by_severity:Object.fromEntries(records.map(r=>[r[2],1])),updated_at:date,
    recent_scans:['Service inventory','Ownership review','Documentation'].map((engagement,i)=>({engagement,profile:'Inventory',targets:['orbit.example'],started_at:new Date(Date.parse(date)-i*86400000).toISOString(),status:'completed'}))};
  return path=>{
    const url=new URL(path,location.href);
    const type=url.searchParams.get('types');
    switch(url.pathname) {
      case '/api/overview':return overview;
      case '/api/graph':return type?{nodes:nodes.filter(n=>n.type===type)}:{nodes:nodes.filter(n=>n.type!=='evidence'),edges:edges.filter(e=>!evidence[e.target])};
      case '/api/timeline':return records.map((r,i)=>({event_type:'Review',label:r[1],timestamp:new Date(Date.parse(date)-i*3600000).toISOString(),entity_type:r[5],details:r[3]}));
      default:if(url.pathname.startsWith('/api/evidence/'))return evidence[url.pathname.split('/').pop()];
    }
    throw new Error('Record unavailable.');
  };
}
