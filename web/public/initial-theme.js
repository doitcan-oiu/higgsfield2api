// Apply the existing shadcn-admin preference before first paint.
(() => {
  const preference = document.cookie.split('; ').find((item) => item.startsWith('vite-ui-theme='))?.slice('vite-ui-theme='.length)
  const light = preference === 'light' || (preference === 'system' && matchMedia('(prefers-color-scheme: light)').matches)
  document.documentElement.classList.toggle('dark', !light)
  document.documentElement.classList.toggle('light', light)
  document.querySelector('meta[name="theme-color"]').content = light ? '#fff' : '#020817'
})()
