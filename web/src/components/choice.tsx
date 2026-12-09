import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'

interface ChoiceProps {
  label: string
  id?: string
  disabled?: boolean
  placeholder?: string
  options: { value: string; label: string }[]
  value: string
  onChange: (value: string) => void
}
export function Choice({
  id,
  disabled,
  label,
  placeholder,
  options,
  value,
  onChange,
}: ChoiceProps) {
  return (
    <Select disabled={disabled} value={value} onValueChange={onChange}>
      <SelectTrigger id={id} aria-label={label} className="max-w-full">
        <SelectValue placeholder={placeholder} />
      </SelectTrigger>
      <SelectContent>
        {options.map((option) => (
          <SelectItem key={option.value} value={option.value}>
            {option.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}
