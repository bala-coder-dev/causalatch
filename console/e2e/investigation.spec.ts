import { readFileSync } from 'node:fs'
import { execFileSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'
import { expect, test } from '@playwright/test'

const manifest=process.env.CAUSALATCH_DEMO_MANIFEST
const credentials=process.env.CAUSALATCH_CONSOLE_PASSWORD
if(!manifest||!credentials)throw new Error('Seed the console demo and configure the console password before running browser tests.')
const fixture=JSON.parse(readFileSync(manifest,'utf8')) as Record<'good'|'denied'|'failed'|'unknown'|'late',string>
const repo=fileURLToPath(new URL('../../',import.meta.url))

test('sign in, inspect the graph and timeline, and follow verified evidence',async({page,request})=>{
  expect((await request.get('/api/v1/incidents')).status()).toBe(401)
  await page.goto('/')
  await page.getByLabel('Username').fill('alice')
  await page.getByLabel('Password',{exact:true}).fill(credentials)
  await page.getByRole('button',{name:'Sign in'}).click()
  await expect(page.getByRole('heading',{name:'Incident overview'})).toBeVisible()
  await expect(page.getByText('Total incidents')).toBeVisible()
  await expect(page.getByRole('link',{name:/^[0-9a-f]{32}$/}).first()).toBeVisible()
  const runLink=page.getByRole('link',{name:fixture.good,exact:true})
  if (await runLink.count()) await runLink.click()
  else {
    await page.getByRole('textbox',{name:'Go to run ID'}).fill(fixture.good)
    await page.getByRole('button',{name:'Open run'}).click()
  }
  await expect(page.getByRole('heading',{name:'Causal graph'})).toBeVisible()
  await page.getByRole('button',{name:'Node record:write-commit',exact:true}).click()
  await expect(page.getByRole('region',{name:'Selection details'}).getByRole('heading',{name:'mutation committed'})).toBeVisible()
  await page.getByRole('button',{name:'timeline',exact:true}).click()
  await page.getByRole('textbox',{name:'Filter events'}).fill('verified')
  const row=page.getByRole('row').filter({hasText:'record:verified'})
  await row.getByRole('button',{name:'Evidence'}).click()
  await expect(page.getByRole('heading',{name:'Evidence explorer'})).toBeVisible()
  await expect(page.getByText('Verified commit',{exact:true}).last()).toBeVisible()
  await page.getByRole('button',{name:'explanation',exact:true}).click()
  await expect(page.getByRole('heading',{name:'Evidence-backed explanation'})).toBeVisible()
  await page.getByRole('button',{name:'Inspect terminal evidence'}).click()
  await expect(page.getByRole('heading',{name:'Causal graph'})).toBeVisible()
  await page.getByRole('button',{name:'Sign out'}).click()
  await expect(page.getByRole('button',{name:'Sign in'})).toBeVisible()
})

test('denial, execution failure, unknown evidence and late telemetry remain distinct',async({page})=>{
  await page.goto(`/incidents/${fixture.denied}?view=evidence`)
  await page.getByLabel('Username').fill('alice')
  await page.getByLabel('Password',{exact:true}).fill(credentials)
  await page.getByRole('button',{name:'Sign in'}).click()
  await expect(page.getByText('Authorization denied',{exact:true})).toBeVisible()
  await expect(page.getByRole('button',{name:/^committed/})).toHaveCount(0)
  await page.goto(`/incidents/${fixture.failed}?view=evidence`)
  await expect(page.getByText('execution failed',{exact:true})).toBeVisible()
  await page.goto(`/incidents/${fixture.unknown}?view=evidence`)
  await expect(page.getByText('Verification unknown',{exact:true}).last()).toBeVisible()
  await expect(page.getByText(/Missing evidence/)).toBeVisible()
  await page.goto(`/incidents/${fixture.late}?view=graph`)
  await expect(page.getByText('Telemetry missing',{exact:true})).toBeVisible()
  execFileSync(process.env.CAUSALATCH_GO || 'go',['test','-count=1','-run','^TestPublishConsoleLateTelemetry$','.'],{cwd:repo,timeout:20000})
  await expect(page.getByText('Telemetry present',{exact:true})).toBeVisible({timeout:18000})
  await page.getByRole('combobox',{name:'Graph source'}).selectOption('otel')
  await expect(page.getByRole('button',{name:/^Node span:/}).first()).toBeVisible()
})

test('dashboard, graph and timeline stay within a narrow viewport',async({page})=>{
  await page.setViewportSize({width:390,height:844})
  await page.goto('/')
  await page.getByLabel('Username').fill('alice')
  await page.getByLabel('Password',{exact:true}).fill(credentials)
  await page.getByRole('button',{name:'Sign in'}).click()
  await expect(page.getByRole('row').first()).toBeVisible()
  const width=()=>page.evaluate(()=>document.documentElement.scrollWidth)
  expect(await width()).toBe(390)
  await page.goto(`/incidents/${fixture.good}`)
  await expect(page.getByRole('heading',{name:'Causal graph'})).toBeVisible()
  expect(await width()).toBe(390)
  const refresh=await page.getByRole('button',{name:'Refresh',exact:true}).boundingBox()
  expect(refresh!.x+refresh!.width).toBeLessThanOrEqual(390)
  await page.getByRole('button',{name:'timeline',exact:true}).click()
  await expect(page.getByRole('heading',{name:'Execution timeline'})).toBeVisible()
  expect(await width()).toBe(390)
})
