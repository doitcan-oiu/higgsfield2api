import { createContext, useContext } from 'react'
import { Link } from '@tanstack/react-router'
import { LogOut } from 'lucide-react'
import {
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  useSidebar,
} from '@/components/ui/sidebar'
import type { SidebarData } from '@/components/layout/types'

export const SessionActions = createContext<() => void>(() => {})
export function TeamSwitcher({ teams }: Pick<SidebarData, 'teams'>) {
  const team = teams[0]
  const { setOpenMobile } = useSidebar()
  return (
    <SidebarMenu>
      <SidebarMenuItem>
        <SidebarMenuButton size="lg" tooltip={team.name} asChild>
          <Link to="/" onClick={() => setOpenMobile(false)}>
            <span className="flex aspect-square size-8 items-center justify-center rounded-lg bg-sidebar-primary text-sidebar-primary-foreground">
              <team.logo className="size-4" />
            </span>
            <span className="grid flex-1 text-start text-sm leading-tight">
              <span className="truncate font-semibold">{team.name}</span>
              <span className="truncate text-xs">{team.plan}</span>
            </span>
          </Link>
        </SidebarMenuButton>
      </SidebarMenuItem>
    </SidebarMenu>
  )
}
export function NavUser({ user }: Pick<SidebarData, 'user'>) {
  const logout = useContext(SessionActions)
  return (
    <SidebarMenu>
      <SidebarMenuItem>
        <SidebarMenuButton size="lg" tooltip="退出登录" aria-label="退出登录" onClick={logout}>
          <LogOut />
          <span className="grid flex-1 text-start text-sm leading-tight">
            <span className="font-medium">{user.name}</span>
            <span className="text-xs text-muted-foreground">退出登录</span>
          </span>
        </SidebarMenuButton>
      </SidebarMenuItem>
    </SidebarMenu>
  )
}
