# IT-100 message table. `go generate ./protocol` turns this into
# messages_gen.go; edit this file, never the generated one.
#
# Format, one message per line, fields separated by "|":
#
#   code | GoName | Human-readable name | doc comment | field field ...
#
# Each field is Name:kind[:GoType][!]
#   dN    unsigned decimal, exactly N digits                  -> int (or GoType)
#   temp  3 digits holding a byte whose top bit is the sign
#         (sign and magnitude, -127 to 127): "005" is 5,
#         "133" is -5                                         -> int
#   b1    one digit, 0 or 1                                   -> bool
#   c1    one character                                       -> byte
#   tN    exactly N characters of text                        -> string
#   t*    the rest of the frame, possibly empty               -> string
#   l2    2-digit length, then that many characters           -> string
#   time  hhmmMMDDYY                                          -> PanelTime
# GoType names the Go type of a d or t field, such as ArmMode or AccessCode.
# A trailing "!" marks a secret (an access code, or a key that may be part of
# one): String and LogValue redact it.
#
# Codes below 500 go from the application to the IT-100; 500 and above come
# from the IT-100.

# --- Application -> IT-100 -------------------------------------------------
000 | Poll                        | Poll                              | Checks that the IT-100 is responding. |
001 | StatusRequest               | Status Request                    | Asks the panel to report the state of every zone, partition and trouble. |
002 | LabelsRequest               | Labels Request                    | Asks the panel to broadcast every programmed label. |
010 | SetTimeAndDate              | Set Time and Date                 | Sets the panel clock. | Time:time
020 | CommandOutputControl        | Command Output Control            | Activates command output Output (1-4) on Partition. | Partition:d1 Output:d1
030 | PartitionArmAway            | Partition Arm Control - Away      | Arms Partition in away mode. | Partition:d1
031 | PartitionArmStay            | Partition Arm Control - Stay      | Arms Partition in stay mode. | Partition:d1
032 | PartitionArmNoEntryDelay    | Partition Arm Control - No Entry Delay | Arms Partition with no entry delay. | Partition:d1
033 | PartitionArmWithCode        | Partition Arm Control - With Code | Arms Partition using an access code (4 or 6 digits). | Partition:d1 AccessCode:t*:AccessCode!
040 | PartitionDisarm             | Partition Disarm Control          | Disarms Partition using an access code (4 or 6 digits). | Partition:d1 AccessCode:t*:AccessCode!
055 | TimeStampControl            | Time Stamp Control                | Turns time stamps on IT-100 output on or off. | Enable:b1
056 | TimeDateBroadcastControl    | Time/Date Broadcast Control       | Turns the periodic time/date broadcast (550) on or off. | Enable:b1
057 | TemperatureBroadcastControl | Temperature Broadcast Control     | Turns temperature broadcasts (561, 562) on or off. | Enable:b1
058 | VirtualKeypadControl        | Virtual Keypad Control            | Turns virtual keypad output (901-907) on or off. | Enable:b1
060 | TriggerPanicAlarm           | Trigger Panic Alarm               | Triggers a fire, ambulance or police panic alarm. | Type:d1:PanicType
070 | KeyPressed                  | Key Pressed                       | Sends one virtual keypad key press. | Key:c1!
080 | BaudRateChange              | Baud Rate Change                  | Changes the IT-100 serial speed. | Rate:d1:BaudRate
095 | GetTemperatureSetPoint      | Get Temperature Set Point         | Asks for the set points of Thermostat (1-4). | Thermostat:d1
096 | TemperatureChange           | Temperature Change                | Changes a thermostat set point held in the IT-100 (send GetTemperatureSetPoint first, SaveTemperatureSetting after). SetPoint is 'C' (cool) or 'H' (heat); Mode is '+' (up 1 degree), '-' (down 1 degree) or '=' (set to Temperature). | Thermostat:d1 SetPoint:c1 Mode:c1 Temperature:temp
097 | SaveTemperatureSetting      | Save Temperature Setting          | Saves the settings of Thermostat (1-4). | Thermostat:d1
200 | CodeSend                    | Code Send                         | Answers a CodeRequired (900) for Partition with an access code of the length it asked for. | Partition:d1 AccessCode:t*:AccessCode!

# --- IT-100 -> application -------------------------------------------------
500 | CommandAcknowledge          | Command Acknowledge               | Acknowledges a command the IT-100 received. | Command:d3:Code
501 | CommandError                | Command Error                     | Reports a command with a bad checksum or format. |
502 | SystemError                 | System Error                      | Reports that the IT-100 rejected a command. | Error:d3:SystemErrorCode
550 | TimeDateBroadcast           | Time/Date Broadcast               | Reports the panel clock. | Time:time
560 | RingDetected                | Ring Detected                     | Reports a ring on the telephone line (needs an Escort 5580TC module). | Time:time
561 | IndoorTemperatureBroadcast  | Indoor Temperature Broadcast      | Reports the indoor temperature at Thermostat. | Thermostat:d1 Temperature:temp
562 | OutdoorTemperatureBroadcast | Outdoor Temperature Broadcast     | Reports the outdoor temperature at Thermostat. | Thermostat:d1 Temperature:temp
563 | ThermostatSetPoints         | Thermostat Set Points             | Reports the cooling and heating set points of Thermostat. | Thermostat:d1 Cool:temp Heat:temp
570 | BroadcastLabel              | Broadcast Labels                  | Reports one programmed label (zone, partition and so on); Text is space-padded to 32 characters. | Label:d3 Text:t*
580 | BaudRateSet                 | Baud Rate Set                     | Reports the IT-100 serial speed. | Rate:d1:BaudRate
601 | ZoneAlarm                   | Zone Alarm                        | Reports an alarm on Zone in Partition. | Partition:d1 Zone:d3
602 | ZoneAlarmRestore            | Zone Alarm Restore                | Reports that the alarm on Zone in Partition has been restored. | Partition:d1 Zone:d3
603 | ZoneTamper                  | Zone Tamper                       | Reports a tamper on Zone in Partition. | Partition:d1 Zone:d3
604 | ZoneTamperRestore           | Zone Tamper Restore               | Reports that the tamper on Zone in Partition has been restored. | Partition:d1 Zone:d3
605 | ZoneFault                   | Zone Fault                        | Reports a fault on Zone. | Zone:d3
606 | ZoneFaultRestore            | Zone Fault Restore                | Reports that the fault on Zone has been restored. | Zone:d3
609 | ZoneOpen                    | Zone Open                         | Reports that Zone opened. | Zone:d3
610 | ZoneRestored                | Zone Restored                     | Reports that Zone closed. | Zone:d3
620 | DuressAlarm                 | Duress Alarm                      | Reports a duress code entry. | Data:d4
621 | FireKeyAlarm                | [F] Key Alarm                     | Reports a fire keypad alarm. |
622 | FireKeyRestore              | [F] Key Restoral                  | Reports that the fire keypad alarm has been restored. |
623 | AuxiliaryKeyAlarm           | [A] Key Alarm                     | Reports an auxiliary (ambulance) keypad alarm. |
624 | AuxiliaryKeyRestore         | [A] Key Restoral                  | Reports that the auxiliary keypad alarm has been restored. |
625 | PanicKeyAlarm               | [P] Key Alarm                     | Reports a panic (police) keypad alarm. |
626 | PanicKeyRestore             | [P] Key Restoral                  | Reports that the panic keypad alarm has been restored. |
631 | AuxiliaryInputAlarm         | Auxiliary Input Alarm             | Reports an auxiliary input alarm. |
632 | AuxiliaryInputAlarmRestore  | Auxiliary Input Alarm Restored    | Reports that the auxiliary input alarm has been restored. |
650 | PartitionReady              | Partition Ready                   | Reports that Partition is ready to arm. | Partition:d1
651 | PartitionNotReady           | Partition Not Ready               | Reports that Partition is not ready to arm. | Partition:d1
652 | PartitionArmed              | Partition Armed - Descriptive Mode | Reports that Partition armed, and how. | Partition:d1 Mode:d1:ArmMode
653 | PartitionReadyToForceArm    | Partition in Ready to Force Arm   | Reports that Partition can be force-armed. | Partition:d1
654 | PartitionInAlarm            | Partition In Alarm                | Reports that Partition is in alarm. | Partition:d1
655 | PartitionDisarmed           | Partition Disarmed                | Reports that Partition disarmed. | Partition:d1
656 | ExitDelayInProgress         | Exit Delay in Progress            | Reports that the exit delay started on Partition. | Partition:d1
657 | EntryDelayInProgress        | Entry Delay in Progress           | Reports that the entry delay started on Partition. | Partition:d1
658 | KeypadLockout               | Keypad Lock-out                   | Reports that Partition's keypads are locked out after bad codes. | Partition:d1
659 | KeypadBlanking              | Keypad Blanking                   | Reports that Partition's keypads are blanked. | Partition:d1
660 | CommandOutputInProgress     | Command Output In Progress        | Reports that a command output is active on Partition. | Partition:d1
670 | InvalidAccessCode           | Invalid Access Code               | Reports that an access code was rejected on Partition. | Partition:d1
671 | FunctionNotAvailable        | Function Not Available            | Reports that a requested function is not available on Partition. | Partition:d1
672 | FailToArm                   | Fail to Arm                       | Reports that Partition failed to arm. | Partition:d1
673 | PartitionBusy               | Partition Busy                    | Reports that Partition is busy. | Partition:d1
700 | UserClosing                 | User Closing                      | Reports that User armed Partition. | Partition:d1 User:d4
701 | SpecialClosing              | Special Closing                   | Reports that Partition was armed by a special method (e.g. quick arm). | Partition:d1
702 | PartialClosing              | Partial Closing                   | Reports that Partition was armed with zones bypassed. | Partition:d1
750 | UserOpening                 | User Opening                      | Reports that User disarmed Partition. | Partition:d1 User:d4
751 | SpecialOpening              | Special Opening                   | Reports that Partition was disarmed by a special method (e.g. keyswitch). | Partition:d1
800 | PanelBatteryTrouble         | Panel Battery Trouble             | Reports a low panel battery. |
801 | PanelBatteryTroubleRestore  | Panel Battery Trouble Restore     | Reports that the panel battery trouble has been restored. |
802 | PanelACTrouble              | Panel AC Trouble                  | Reports a loss of AC power at the panel. |
803 | PanelACRestore              | Panel AC Restore                  | Reports that AC power at the panel has been restored. |
806 | SystemBellTrouble           | System Bell Trouble               | Reports a bell circuit trouble. |
807 | SystemBellTroubleRestore    | System Bell Trouble Restoral      | Reports that the bell circuit trouble has been restored. |
810 | TLMLine1Trouble             | TLM Line 1 Trouble                | Reports a telephone line 1 monitoring trouble. |
811 | TLMLine1TroubleRestore      | TLM Line 1 Trouble Restored       | Reports that the telephone line 1 trouble has been restored. |
812 | TLMLine2Trouble             | TLM Line 2 Trouble                | Reports a telephone line 2 monitoring trouble. |
813 | TLMLine2TroubleRestore      | TLM Line 2 Trouble Restored       | Reports that the telephone line 2 trouble has been restored. |
814 | FTCTrouble                  | FTC Trouble                       | Reports a failure to communicate with the monitoring station. |
816 | BufferNearFull              | Buffer Near Full                  | Reports that the panel event buffer is nearly full. |
821 | DeviceLowBattery            | General Device Low Battery        | Reports a low battery in the wireless device on Zone. | Zone:d3
822 | DeviceLowBatteryRestore     | General Device Low Battery Restore | Reports that the low battery on Zone has been restored. | Zone:d3
825 | WirelessKeyLowBattery       | Wireless Key Low Battery Trouble  | Reports a low battery in wireless key Key (1-16). | Key:d3
826 | WirelessKeyLowBatteryRestore | Wireless Key Low Battery Trouble Restore | Reports that the low battery in wireless key Key has been restored. | Key:d3
827 | HandheldKeypadLowBattery    | Handheld Keypad Low Battery Trouble | Reports a low battery in handheld keypad Keypad (1-4). | Keypad:d3
828 | HandheldKeypadLowBatteryRestore | Handheld Keypad Low Battery Restore | Reports that the low battery in handheld keypad Keypad has been restored. | Keypad:d3
829 | SystemTamper                | General System Tamper             | Reports a tamper on a system module. |
830 | SystemTamperRestore         | General System Tamper Restore     | Reports that the system tamper has been restored. |
831 | HomeAutomationTrouble       | Home Automation Trouble           | Reports a home automation module trouble. |
832 | HomeAutomationTroubleRestore | Home Automation Trouble Restore  | Reports that the home automation trouble has been restored. |
840 | TroubleLEDOn                | Trouble Status (LED On)           | Reports that the trouble LED came on for Partition. | Partition:d1
841 | TroubleLEDOff               | Trouble Status Restore (LED Off)  | Reports that the trouble LED went off for Partition. | Partition:d1
842 | FireTroubleAlarm            | Fire Trouble Alarm                | Reports a fire trouble. |
843 | FireTroubleAlarmRestore     | Fire Trouble Alarm Restored       | Reports that the fire trouble has been restored. |
896 | KeybusFault                 | Keybus Fault                      | Reports a fault on the Keybus between the IT-100 and the panel. |
897 | KeybusFaultRestore          | Keybus Fault Restore              | Reports that the Keybus fault has been restored. Sent in every status report when there is no fault. |
900 | CodeRequired                | Code Required                     | Asks for an access code of Length digits for Partition; answer with CodeSend. | Partition:d1 Length:d1
901 | LCDUpdate                   | LCD Update                        | Writes Text to the virtual keypad LCD at Line (0-1), Column (0-15). | Line:d1 Column:d2 Text:l2
902 | LCDCursor                   | LCD Cursor                        | Moves the virtual keypad cursor. | Type:d1:CursorType Line:d1 Column:d2
903 | LEDStatus                   | LED Status                        | Reports the state of one virtual keypad LED. | LED:d1:LED State:d1:LEDState
904 | BeepStatus                  | Beep Status                       | Reports that the keypad beeped Count (0-255) times. | Count:d3
905 | ToneStatus                  | Tone Status                       | Reports a keypad tone: constant or Beeps beeps every Interval seconds. | Constant:b1 Beeps:d1 Interval:d2
906 | BuzzerStatus                | Buzzer Status                     | Reports that the keypad buzzer sounded for Seconds (0-255). | Seconds:d3
907 | DoorChimeStatus             | Door Chime Status                 | Reports a keypad door chime. |
908 | SoftwareVersion             | Software Version                  | Reports the IT-100 firmware version as VVSSXX. | Version:t6
