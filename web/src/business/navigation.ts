import { Activity, Film, ImageIcon, Layers3, ScrollText, Settings2, UsersRound } from 'lucide-react'
import type { SidebarData } from '@/components/layout/types'

export const pages = [
  { title: '运行概览', url: '/', icon: Activity },
  { title: '账号管理', url: '/accounts', icon: UsersRound },
  { title: '图片任务', url: '/jobs/images', icon: ImageIcon },
  { title: '视频任务', url: '/jobs/videos', icon: Film },
  { title: '事件日志', url: '/logs', icon: ScrollText },
  { title: '调度设置', url: '/settings', icon: Settings2 },
]
export const sidebarData: SidebarData = {
  user: { name: '网关管理员', email: '', avatar: '' },
  teams: [{ name: 'Higgsfield API', plan: 'MCP 网关', logo: Layers3 }],
  navGroups: [
    { title: '工作台', items: pages.slice(0, 4) },
    { title: '运行管理', items: pages.slice(4) },
  ],
}
