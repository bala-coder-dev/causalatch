import { expect, test } from '@playwright/test'

const run='0123456789abcdef0123456789abcdef'

for(const size of [1000,10000]){
  test(`bounded rendering with ${size} synthetic spans`,async({page,context})=>{
    const trace='0123456789abcdef0123456789abcdef'
    const nodes=Array.from({length:size},(_,i)=>({
      id:`span:${trace}:${(i+1).toString(16).padStart(16,'0')}`,
      kind:'execute_tool',source:'otel',startNs:String(1797908552721000000n+BigInt(i)*1000000n),
      endNs:String(1797908552721000000n+BigInt(i+1)*1000000n),
    }))
    const edges=nodes.slice(1).map((node,i)=>({
      id:`span_parent|${nodes[i].id}|${node.id}`,from:nodes[i].id,to:node.id,kind:'span_parent',source:'otel',
    }))
    const fixture=JSON.stringify({runId:run,graph:{nodes,edges,issues:[]},explanation:{
      summary:'Synthetic scale fixture.',outcome:'UNKNOWN',complete:false,confidence:'unknown',
      runtimeEvidence:'missing',telemetryEvidence:'present',retries:[],deadlineDecisions:[],dependencies:[],mutations:[],issues:[],
    }})
    await page.route('**/api/v1/session',route=>route.fulfill({status:204}))
    await page.route(`**/api/v1/incidents/${run}`,route=>route.fulfill({status:200,contentType:'application/json',body:fixture}))
    const cdp=await context.newCDPSession(page)
    const started=Date.now()
    await page.goto(`/incidents/${run}`)
    await page.getByRole('combobox',{name:'Graph source'}).selectOption('otel')
    await expect(page.getByRole('button',{name:/^Node span:/})).toHaveCount(120)
    const graphMs=Date.now()-started
    const timelineStarted=Date.now()
    await page.getByRole('button',{name:'timeline',exact:true}).click()
    await expect(page.getByRole('row')).toHaveCount(51)
    const timelineMs=Date.now()-timelineStarted
    await cdp.send('HeapProfiler.collectGarbage')
    const {usedSize}=await cdp.send('Runtime.getHeapUsage')
    console.log(`scale ${size}: graphReadyMs=${graphMs}, timelineSwitchMs=${timelineMs}, heapBytes=${Math.round(usedSize)}, payloadBytes=${Buffer.byteLength(fixture)}`)
  })
}
