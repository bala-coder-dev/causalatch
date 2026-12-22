import { defineConfig } from '@playwright/test'

export default defineConfig({
  testDir:'./e2e',
  workers:1,
  timeout:45000,
  use:{channel:process.env.CAUSALATCH_BROWSER_CHANNEL,baseURL:'http://127.0.0.1:8090',viewport:{width:1440,height:960}},
})
