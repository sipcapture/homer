import { useMemo, useState } from 'react'
import { RefreshCw, Save } from 'lucide-react'
import { Button } from '@/components/ui/button'
import {
  Card,
  CardContent,
  CardDescription,
  CardFooter,
  CardHeader,
  CardTitle,
} from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { cn } from '@/lib/utils'
import { SettingsPageHeader } from './SettingsPageHeader'
import UserAvatar from '@/components/UserAvatar'
import { apiPatch } from '../api'
import { useLocale } from '@/components/locale/locale-provider'
import { useDefaultDetailsTab } from '@/components/details-tab/details-tab-provider'

const LOCALE_TAGS = [
  'ar-EG', 'ar-SA', 'bg-BG', 'ca-ES', 'cs-CZ', 'da-DK',
  'de-AT', 'de-CH', 'de-DE', 'el-GR',
  'en-AU', 'en-CA', 'en-GB', 'en-IE', 'en-IN', 'en-NZ', 'en-US', 'en-ZA',
  'es-AR', 'es-ES', 'es-MX', 'et-EE', 'fi-FI',
  'fr-BE', 'fr-CA', 'fr-CH', 'fr-FR',
  'he-IL', 'hi-IN', 'hr-HR', 'hu-HU', 'id-ID', 'is-IS',
  'it-CH', 'it-IT', 'ja-JP', 'ko-KR',
  'lt-LT', 'lv-LV', 'ms-MY',
  'nb-NO', 'nl-BE', 'nl-NL', 'nn-NO',
  'pl-PL', 'pt-BR', 'pt-PT',
  'ro-RO', 'ru-RU', 'sk-SK', 'sl-SI', 'sr-RS',
  'sv-FI', 'sv-SE',
  'th-TH', 'tr-TR', 'uk-UA', 'vi-VN',
  'zh-CN', 'zh-HK', 'zh-TW',
]

function localeLabel(tag: string, displayLocale: string): string {
  try {
    const loc = new Intl.Locale(tag)
    const langNames = new Intl.DisplayNames([displayLocale, 'en'], { type: 'language' })
    const regionNames = new Intl.DisplayNames([displayLocale, 'en'], { type: 'region' })
    const lang = langNames.of(loc.language) || loc.language
    const region = loc.region ? regionNames.of(loc.region) : ''
    return region ? `${lang} (${region})` : lang
  } catch {
    return tag
  }
}

function previewDate(locale: string): string {
  const sample = new Date(2026, 5, 1, 14, 30, 0)
  try {
    return new Intl.DateTimeFormat(locale, {
      year: 'numeric',
      month: 'numeric',
      day: 'numeric',
      hour: 'numeric',
      minute: 'numeric',
      second: 'numeric',
    }).format(sample)
  } catch {
    return ''
  }
}

interface Me {
  username?: string
  display_name?: string
  guid?: string
  group?: string
  user_group?: string
  admin?: boolean
  email?: string
}

interface ProfilePanelProps {
  me: Me | null
  avatarUrl?: string | null
  loading?: boolean
  onRefresh?: () => void
  readOnly?: boolean
}

export default function ProfilePanel({
  me,
  avatarUrl = null,
  loading,
  onRefresh,
  readOnly = false,
}: ProfilePanelProps) {
  const [email, setEmail] = useState(me?.email || '')
  const [password, setPassword] = useState('')
  const [currentPassword, setCurrentPassword] = useState('')
  const [status, setStatus] = useState('')
  const [error, setError] = useState('')
  const [saving, setSaving] = useState(false)
  const { locale, setLocale, resolved, auto } = useLocale()
  const { defaultDetailsTab, setDefaultDetailsTab } = useDefaultDetailsTab()
  const localeChoices = useMemo(() => {
    const collator = new Intl.Collator(resolved)
    return LOCALE_TAGS
      .map((tag) => ({ value: tag, label: localeLabel(tag, resolved) }))
      .sort((a, b) => collator.compare(a.label, b.label))
  }, [resolved])
  const hasLocaleChoice = locale === 'auto' || LOCALE_TAGS.includes(locale)
  const sample = previewDate(resolved)

  const saveProfile = async () => {
    if (readOnly) {
      setError('Access denied')
      return
    }
    setSaving(true)
    setStatus('')
    setError('')
    try {
      const payload: Record<string, string> = {}
      const nextEmail = email.trim()
      const emailChanged = nextEmail !== '' && nextEmail.toLowerCase() !== (me?.email || '').trim().toLowerCase()
      if (emailChanged) payload.email = nextEmail
      if (password.trim()) payload.password = password.trim()
      if (!Object.keys(payload).length) {
        setError('Nothing to update')
        return
      }
      // The server asks for the current password before it changes the
      // password or the email address, so a borrowed session cannot.
      if (!currentPassword) {
        setError('Enter your current password to change the email or the password')
        return
      }
      payload.current_password = currentPassword
      await apiPatch('/me', payload)
      setPassword('')
      setCurrentPassword('')
      setStatus('Profile updated')
      onRefresh?.()
    } catch (err) {
      setError(err.message)
    } finally {
      setSaving(false)
    }
  }

  return (
    <div className="space-y-6">
      <SettingsPageHeader
        title="Profile"
        description="View your identity and update your email or password."
        actions={
          <Button variant="outline" size="sm" onClick={onRefresh} disabled={loading}>
            <RefreshCw className={cn('mr-1.5 size-4', loading && 'animate-spin')} />
            Refresh
          </Button>
        }
      />

      {error && (
        <Alert variant="destructive">
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      )}
      {status && (
        <Alert>
          <AlertDescription>{status}</AlertDescription>
        </Alert>
      )}

      <Card>
        <CardHeader className="flex flex-row items-center gap-4 space-y-0">
          <UserAvatar
            label={me?.display_name || me?.username || 'User'}
            imageUrl={avatarUrl}
            size="md"
          />
          <div className="min-w-0 flex-1">
          <CardTitle>Identity</CardTitle>
          <CardDescription>
            Details inherited from your authentication provider.
          </CardDescription>
          </div>
        </CardHeader>
        <CardContent>
          <dl className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <Field label="Username" value={me?.username || '—'} />
            <Field label="GUID" value={me?.guid || '—'} mono />
            <Field label="Group" value={me?.group || me?.user_group || '—'} />
            <div className="flex flex-col gap-1">
              <dt className="text-xs font-medium uppercase tracking-wider text-muted-foreground">
                Admin
              </dt>
              <dd>
                <Badge variant={me?.admin ? 'default' : 'secondary'}>
                  {me?.admin ? 'Yes' : 'No'}
                </Badge>
              </dd>
            </div>
          </dl>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>Credentials</CardTitle>
          <CardDescription>
            Update your contact email or rotate your password.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="grid gap-2">
            <Label htmlFor="profile-email">Email</Label>
            <Input
              id="profile-email"
              type="email"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              placeholder="user@example.com"
              disabled={readOnly}
            />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="profile-password">New password</Label>
            <Input
              id="profile-password"
              type="password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              placeholder="Leave blank to keep current"
              autoComplete="new-password"
              disabled={readOnly}
            />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="profile-current-password">Current password</Label>
            <Input
              id="profile-current-password"
              type="password"
              value={currentPassword}
              onChange={(e) => setCurrentPassword(e.target.value)}
              placeholder="Required to change the email or the password"
              autoComplete="current-password"
              disabled={readOnly}
            />
            <p className="text-xs text-muted-foreground">
              Changing the password signs out your other sessions.
            </p>
          </div>
          {readOnly && (
            <p className="text-sm text-muted-foreground">
              Profile editing is disabled for your role.
            </p>
          )}
        </CardContent>
        <CardFooter className="justify-end">
          <Button onClick={saveProfile} disabled={saving || readOnly}>
            <Save className="mr-1.5 size-4" />
            {saving ? 'Saving...' : 'Save profile'}
          </Button>
        </CardFooter>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>Date &amp; time format</CardTitle>
          <CardDescription>
            Controls how dates and times are rendered across the dashboard. Auto follows the
            primary language of this browser ({auto}). Stored in this browser only.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="grid gap-2 sm:max-w-md">
            <Label htmlFor="profile-locale">Locale</Label>
            <Select value={locale} onValueChange={(v) => setLocale(v)}>
              <SelectTrigger id="profile-locale" className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="auto">{`Auto · ${auto}`}</SelectItem>
                {!hasLocaleChoice && (
                  <SelectItem value={locale}>
                    {localeLabel(locale, resolved)} · {locale}
                  </SelectItem>
                )}
                {localeChoices.map((c) => (
                  <SelectItem key={c.value} value={c.value}>
                    {c.label} · {c.value}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className="text-sm">
            <span className="text-muted-foreground">Sample: </span>
            <span className="font-mono">{sample}</span>
          </div>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>Transaction view</CardTitle>
          <CardDescription>
            Controls which tab a transaction opens on by default. Stored in this browser only.
          </CardDescription>
        </CardHeader>
        <CardContent>
          <div className="grid gap-2 sm:max-w-md">
            <Label htmlFor="profile-default-details-tab">Default tab</Label>
            <Select value={defaultDetailsTab} onValueChange={(v) => setDefaultDetailsTab(v as 'flow' | 'messages')}>
              <SelectTrigger id="profile-default-details-tab" className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="messages">Messages</SelectItem>
                <SelectItem value="flow">Call Flow</SelectItem>
              </SelectContent>
            </Select>
          </div>
        </CardContent>
      </Card>
    </div>
  )
}

function Field({
  label,
  value,
  mono,
}: {
  label: string
  value: string
  mono?: boolean
}) {
  return (
    <div className="flex flex-col gap-1">
      <dt className="text-xs font-medium uppercase tracking-wider text-muted-foreground">
        {label}
      </dt>
      <dd className={cn('text-sm text-foreground', mono && 'font-mono')}>{value}</dd>
    </div>
  )
}
