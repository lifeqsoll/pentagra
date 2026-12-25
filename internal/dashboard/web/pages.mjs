import {build} from 'esbuild';
import {copyFile,mkdir} from 'node:fs/promises';
const dir='pages';
await mkdir(dir,{recursive:true});
for(const name of ['index.html','style.css']) await copyFile('dist/'+name,dir+'/'+name);
await build({entryPoints:['src/app.js'],bundle:true,minify:true,define:{PAGES:'true'},outfile:dir+'/app.js',legalComments:'external'});
