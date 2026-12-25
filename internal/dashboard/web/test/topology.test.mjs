import test from 'node:test';
import assert from 'node:assert/strict';
import { topology } from '../src/topology.mjs';
const nodes = ['a','b','c','d'].map(id=>({id,label:id,type:id==='c'?'finding':'host'}));
const edges = [['a','b'],['b','c'],['c','a'],['b','x']].map(([source,target])=>({source,target}));
test('cycles, disconnected nodes and missing endpoints',()=>{
  const graph=topology(nodes,edges);
  assert.equal(graph.edges.length,3);
  assert.deepEqual(graph.columns.flat().map(n=>n.id).sort(),['a','b','c','d']);
});
test('filters retain direct context only',()=>{
  const graph=topology(nodes,edges,'C','finding');
  assert.equal(graph.matches.size,1);
  assert.equal(graph.edges.length,2);
  assert.equal(topology(nodes,edges,'unknown').columns.length,0);
});
test('a large neighborhood stays bounded and exports only visible endpoints',()=>{
  const many=Array.from({length:200},(_,i)=>({id:String(i),label:'item '+i,type:'host'}));
  const graph=topology(many,many.slice(1).map(n=>({source:'0',target:n.id})),'item 0');
  assert.equal(graph.limited,true);
  const ids=new Set(graph.columns.flat().map(n=>n.id));
  assert.equal(ids.size,120);
  assert.ok(graph.edges.every(e=>ids.has(e.source)&&ids.has(e.target)));
});
